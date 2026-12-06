#!/usr/bin/env python3
"""Read-only inventory of projected publication version hosts (dN) with 502 alert.

Reads the NPM publisher state document without ever writing it, derives the
version hostnames projected for each publication (for example
1022-d9.cloudiff.duckdns.org) and optionally probes them over HTTPS to flag
502/unreachable projections left behind after a promotion.

Safety contract:
- never writes state.json or http.conf and never reloads the proxy;
- never prints configuration contents, credentials or private targets;
- only public DuckDNS hostnames derived from integer publication/deploy numbers;
- TLS verification is intentionally disabled for the reachability probe and the
  report states that explicitly.
"""
from __future__ import annotations

import argparse
import json
import re
import ssl
import urllib.error
import urllib.request
from pathlib import Path

DEFAULT_STATE = Path('/var/lib/cloudif-npm-publisher/state.json')
MAX_STATE_BYTES = 8 * 1024 * 1024
HOST_RE = re.compile(r'^[0-9]{1,6}-d[0-9]{1,6}\.cloudiff\.duckdns\.org$')
ALIAS_HOST_RE = re.compile(r'^[0-9]{1,6}\.[a-z0-9][a-z0-9-]{0,62}\.cloudiff\.duckdns\.org$')
SCHEMA = 'publication-dn-hosts-readonly/1'


def version_host(public_number, deploy_number):
    return f'{int(public_number)}-d{int(deploy_number)}.cloudiff.duckdns.org'


def alias_version_host(alias, deploy_number):
    return f'{int(deploy_number)}.{str(alias).strip().lower()}.cloudiff.duckdns.org'


def _integer(value):
    try:
        return int(value)
    except (TypeError, ValueError):
        return None


def scan_state(state):
    """Derive projected version hosts from a publisher state document."""
    items = {}
    if not isinstance(state, dict):
        return []
    projects = state.get('projects')
    if isinstance(projects, dict):
        for public_key, project in projects.items():
            public_number = _integer(public_key)
            if public_number is None or not isinstance(project, dict):
                continue
            active = _integer(project.get('active_deploy')) or 0
            versions = project.get('versions')
            if not isinstance(versions, dict):
                continue
            for deploy_key in versions:
                deploy_number = _integer(deploy_key)
                if deploy_number is None:
                    continue
                host = version_host(public_number, deploy_number)
                if not HOST_RE.fullmatch(host):
                    continue
                items[host] = {
                    'public_number': public_number,
                    'deploy_number': deploy_number,
                    'alias': '',
                    'host': host,
                    'active_deploy': deploy_number == active,
                    'orphan_version': active > 0 and deploy_number != active,
                }
    aliases = state.get('aliases')
    if isinstance(aliases, dict):
        for alias_key, alias in aliases.items():
            if not isinstance(alias, dict):
                continue
            public_number = _integer(alias.get('public_number'))
            deploy_number = _integer(alias.get('active_deploy'))
            if public_number is None or deploy_number is None:
                continue
            host = alias_version_host(alias_key, deploy_number)
            if not ALIAS_HOST_RE.fullmatch(host):
                continue
            items.setdefault(host, {
                'public_number': public_number,
                'deploy_number': deploy_number,
                'alias': str(alias_key).strip().lower(),
                'host': host,
                'active_deploy': True,
                'orphan_version': False,
            })
    return sorted(items.values(), key=lambda item: (item['public_number'], item['deploy_number'], item['host']))


def probe_host(host, timeout=5.0):
    """Single read-only HTTPS reachability probe; never sends credentials."""
    context = ssl._create_unverified_context()
    request = urllib.request.Request(
        'https://' + host + '/',
        method='GET',
        headers={'Accept': 'text/html', 'User-Agent': 'pgh-dn-scan-readonly/1'},
    )
    try:
        with urllib.request.urlopen(request, timeout=timeout, context=context) as response:
            return {'http_status': int(getattr(response, 'status', 0) or 0), 'reachable': True, 'error': ''}
    except urllib.error.HTTPError as exc:
        return {'http_status': int(exc.code), 'reachable': True, 'error': ''}
    except Exception as exc:  # noqa: BLE001 - reachability only, never re-raised
        return {'http_status': None, 'reachable': False, 'error': type(exc).__name__}


def classify(host_item, probe):
    status = probe.get('http_status')
    reachable = bool(probe.get('reachable'))
    alert = bool(status is not None and 500 <= int(status) <= 599)
    return {
        **host_item,
        'http_status': status,
        'reachable': reachable,
        'error': probe.get('error', ''),
        'alert_502': alert,
        'dead_projection': bool(alert or not reachable),
    }


def load_state(path):
    """Read the publisher state without writing, truncating or locking it."""
    try:
        state_path = Path(path)
        if not state_path.is_file():
            return None, 'BLOCKED_STATE_MISSING'
        if state_path.stat().st_size > MAX_STATE_BYTES:
            return None, 'BLOCKED_STATE_TOO_LARGE'
        with state_path.open('r', encoding='utf-8') as handle:
            state = json.load(handle)
    except (OSError, ValueError):
        return None, 'BLOCKED_STATE_UNREADABLE'
    if not isinstance(state, dict):
        return None, 'BLOCKED_STATE_INVALID'
    return state, 'OK'


def build_report(state, prober=None):
    hosts = scan_state(state)
    if prober is not None:
        hosts = [classify(item, prober(item['host'])) for item in hosts]
    return {
        'schema': SCHEMA,
        'no_mutation': True,
        'state_read_only': True,
        'secrets_printed': False,
        'tls_verified': False,
        'total': len(hosts),
        'with_502': sum(1 for item in hosts if item.get('alert_502')),
        'dead_projections': sum(1 for item in hosts if item.get('dead_projection')),
        'orphan_versions': sum(1 for item in hosts if item.get('orphan_version')),
        'hosts': hosts,
    }


def main(argv=None):
    parser = argparse.ArgumentParser(description='Read-only scan of projected publication dN hosts (502 alert).')
    parser.add_argument('--state', default=str(DEFAULT_STATE), help='publisher state document (read-only)')
    parser.add_argument('--http', action='store_true', help='probe each host over HTTPS (read-only reachability)')
    parser.add_argument('--timeout', type=float, default=5.0, help='per-host probe timeout in seconds')
    parser.add_argument('--json', action='store_true', help='single-line JSON output')
    parser.add_argument('--fail-on-502', action='store_true', help='exit 2 when any projected host answers 5xx')
    args = parser.parse_args(argv)
    state, status = load_state(args.state)
    if state is None:
        report = {'schema': SCHEMA, 'status': status, 'no_mutation': True, 'secrets_printed': False}
        print(json.dumps(report, ensure_ascii=False) if args.json else status)
        return 0
    prober = (lambda host: probe_host(host, timeout=args.timeout)) if args.http else None
    report = build_report(state, prober)
    report['status'] = 'OK'
    if args.json:
        print(json.dumps(report, ensure_ascii=False, sort_keys=True))
    else:
        print(json.dumps(report, ensure_ascii=False, sort_keys=True, indent=2))
    if args.fail_on_502 and report['with_502']:
        return 2
    return 0


if __name__ == '__main__':
    raise SystemExit(main())
