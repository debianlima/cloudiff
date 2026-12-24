#!/usr/bin/env python3
"""CloudIF commit alias: immutable public URL per publication commit.

The alias is <public_number>-<commit7>.cloudiff.duckdns.org and reuses the
upstream already allocated to the versioned publication vhost. Creation is
idempotent, never deletes hosts and fails closed when the Nginx Proxy Manager
API credential is absent.
"""
import json
import re
import sqlite3
import urllib.error
import urllib.parse
import urllib.request
from pathlib import Path

DB = Path('/var/lib/cloudif/portal/cloudif-portal.db')
CREDENTIALS = Path('/etc/cloudif/npm-api-client.env')
DOMAIN_SUFFIX = 'cloudiff.duckdns.org'
COPIED_FIELDS = (
    'forward_scheme', 'forward_host', 'forward_port', 'certificate_id',
    'ssl_forced', 'hsts_enabled', 'hsts_subdomains', 'http2_support',
    'block_exploits', 'allow_websocket_upgrade', 'access_list_id',
)


def _env(path):
    values = {}
    target = Path(path)
    if target.exists():
        for line in target.read_text(errors='ignore').splitlines():
            text = line.strip()
            if text and not text.startswith('#') and '=' in text:
                key, value = text.split('=', 1)
                values[key.strip()] = value.strip().strip('"\'')
    return values


def _credentials():
    cfg = _env(CREDENTIALS)
    base = (cfg.get('NPM_API_URL') or '').rstrip('/')
    email = cfg.get('NPM_API_EMAIL') or ''
    secret = cfg.get('NPM_API_PASSWORD') or ''
    if not (base and email and secret):
        raise RuntimeError('npm_api_credentials_missing')
    return base, email, secret


def _request(method, url, payload=None, token='', timeout=30):
    headers = {'Accept': 'application/json'}
    data = None
    if payload is not None:
        data = json.dumps(payload, separators=(',', ':')).encode()
        headers['Content-Type'] = 'application/json'
    if token:
        headers['Authorization'] = 'Bearer ' + token
    request = urllib.request.Request(url, data=data, method=method, headers=headers)
    try:
        with urllib.request.urlopen(request, timeout=timeout) as response:
            body = response.read()
            return response.status, (json.loads(body) if body else {})
    except urllib.error.HTTPError as error:
        body = error.read()
        try:
            return error.code, (json.loads(body) if body else {})
        except Exception:
            return error.code, {}


def commit_hostname(public_number, commit):
    digest = re.sub(r'[^a-f0-9]', '', str(commit or '').lower())[:7]
    if len(digest) != 7:
        raise ValueError('invalid_commit')
    number = int(public_number)
    if number <= 0:
        raise ValueError('invalid_public_number')
    return '{}-{}.{}'.format(number, digest, DOMAIN_SUFFIX)


def _publication(slug, publication_number):
    if not re.fullmatch(r'[a-z0-9][a-z0-9-]{0,62}', str(slug or '')):
        raise ValueError('invalid_project_slug')
    con = sqlite3.connect('file:' + str(DB) + '?mode=ro', uri=True)
    con.row_factory = sqlite3.Row
    try:
        row = con.execute(
            'select publication_number,deploy_number,hostname from production_releases '
            'where project_slug=? and publication_number=?',
            (slug, int(publication_number)),
        ).fetchone()
        if not row:
            raise RuntimeError('publication_not_found')
        hostname = str(row['hostname'] or '')
        match = re.match(r'^(\d+)-', hostname)
        number = int(match.group(1)) if match else 0
        if not number:
            ids = con.execute(
                'select public_number from project_public_ids where project_slug=?', (slug,)
            ).fetchone()
            number = int(ids['public_number']) if ids else 0
        publish = con.execute(
            'select commit_sha from project_publications '
            'where project_slug=? and deploy_number=?',
            (slug, int(row['deploy_number'] or 0)),
        ).fetchone()
        return {
            'publicNumber': number,
            'hostname': hostname,
            'commit': str(publish['commit_sha'] or '') if publish else '',
        }
    finally:
        con.close()


def _find_host(hosts, domain):
    for host in hosts:
        if domain in (host.get('domain_names') or []):
            return host
    return None


def alias_plan(hostname, source, existing):
    if source is None:
        raise RuntimeError('publication_vhost_missing')
    if not source.get('forward_host') or not source.get('forward_port'):
        raise RuntimeError('publication_vhost_upstream_missing')
    payload = {name: source.get(name) for name in COPIED_FIELDS}
    payload['domain_names'] = [hostname]
    payload['meta'] = {'cloudif_commit_alias': True}
    if existing is None:
        return {'action': 'created', 'payload': payload, 'existingId': None}
    same = all(existing.get(name) == payload.get(name) for name in COPIED_FIELDS)
    if same:
        return {'action': 'unchanged', 'payload': payload, 'existingId': existing.get('id')}
    return {'action': 'updated', 'payload': payload, 'existingId': existing.get('id')}


def commit_alias_ensure(slug, publication_number, dry_run=False):
    publication = _publication(slug, publication_number)
    hostname = commit_hostname(publication['publicNumber'], publication['commit'])
    base, email, secret = _credentials()
    status, data = _request('POST', base + '/api/tokens', {'identity': email, 'secret': secret})
    token = str(data.get('token') or '')
    if status // 100 != 2 or not token:
        raise RuntimeError('npm_api_auth_failed')
    status, hosts = _request('GET', base + '/api/nginx/proxy-hosts', token=token)
    if status // 100 != 2 or not isinstance(hosts, list):
        raise RuntimeError('npm_api_hosts_unavailable')
    source = _find_host(hosts, publication['hostname']) if publication['hostname'] else None
    plan = alias_plan(hostname, source, _find_host(hosts, hostname))
    result = {
        'ok': True,
        'project': slug,
        'publicationNumber': int(publication_number),
        'hostname': hostname,
        'url': 'https://' + hostname + '/',
        'action': plan['action'],
        'upstream': {'scheme': plan['payload']['forward_scheme'], 'host': plan['payload']['forward_host'], 'port': plan['payload']['forward_port']},
        'dryRun': bool(dry_run),
        'secretValuesIncluded': False,
    }
    if dry_run or plan['action'] == 'unchanged':
        if plan['existingId'] is not None:
            result['hostId'] = plan['existingId']
        return result
    if plan['action'] == 'created':
        status, created = _request('POST', base + '/api/nginx/proxy-hosts', plan['payload'], token=token)
        if status // 100 != 2:
            raise RuntimeError('npm_api_create_failed')
        result['hostId'] = created.get('id')
        return result
    status, updated = _request('PUT', base + '/api/nginx/proxy-hosts/' + str(plan['existingId']), plan['payload'], token=token)
    if status // 100 != 2:
        raise RuntimeError('npm_api_update_failed')
    result['hostId'] = updated.get('id') or plan['existingId']
    return result


def commit_alias_safe(slug, publication_number):
    """Publish-side hook: never breaks a release when the alias is unavailable."""
    import os
    if str(os.environ.get('CLOUDIF_COMMIT_ALIAS_ENABLED', '0')).strip() not in {'1', 'true', 'yes'}:
        return {'ok': True, 'enabled': False, 'skipped': 'feature_disabled', 'secretValuesIncluded': False}
    try:
        return {**commit_alias_ensure(slug, publication_number), 'enabled': True}
    except Exception as error:
        return {'ok': False, 'enabled': True, 'error': str(error), 'secretValuesIncluded': False}
