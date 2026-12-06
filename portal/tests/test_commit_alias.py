#!/usr/bin/env python3
import importlib.util
import json
import os
import sqlite3
import tempfile
import threading
import unittest
import urllib.parse
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

MODULE_PATH = Path(__file__).resolve().parent.parent / 'legacy' / 'cloudif_portal_commit_alias.py'
ALT_PATH = Path(__file__).resolve().parent.parent.parent / 'components' / 'control-plane' / 'srv' / 'cloudif' / 'lib' / 'cloudif_portal_commit_alias.py'


def load_module(path):
    spec = importlib.util.spec_from_file_location('commit_alias_module', path)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


class FakeNpm:
    def __init__(self, hosts):
        self.hosts = hosts
        self.calls = []
        outer = self

        class Handler(BaseHTTPRequestHandler):
            def log_message(self, *args):
                return

            def _send(self, status, payload):
                body = json.dumps(payload).encode()
                self.send_response(status)
                self.send_header('Content-Type', 'application/json')
                self.send_header('Content-Length', str(len(body)))
                self.end_headers()
                self.wfile.write(body)

            def do_POST(self):
                length = int(self.headers.get('Content-Length', '0') or 0)
                body = json.loads(self.rfile.read(length) or b'{}')
                outer.calls.append(('POST', self.path, body))
                if self.path == '/api/tokens':
                    return self._send(200, {'token': 'test-token'})
                if self.path == '/api/nginx/proxy-hosts':
                    created = dict(body, id=99)
                    outer.hosts.append(created)
                    return self._send(201, created)
                return self._send(404, {'error': 'not_found'})

            def do_PUT(self):
                length = int(self.headers.get('Content-Length', '0') or 0)
                body = json.loads(self.rfile.read(length) or b'{}')
                outer.calls.append(('PUT', self.path, body))
                for host in outer.hosts:
                    if '/api/nginx/proxy-hosts/' + str(host.get('id')) == self.path:
                        host.update(body)
                        return self._send(200, host)
                return self._send(404, {'error': 'not_found'})

            def do_GET(self):
                outer.calls.append(('GET', self.path, None))
                if self.path.startswith('/api/nginx/proxy-hosts'):
                    return self._send(200, outer.hosts)
                return self._send(404, {'error': 'not_found'})

            def do_DELETE(self):
                outer.calls.append(('DELETE', self.path, None))
                return self._send(405, {'error': 'not_allowed'})

        self.server = ThreadingHTTPServer(('127.0.0.1', 0), Handler)
        self.thread = threading.Thread(target=self.server.serve_forever, daemon=True)

    @property
    def url(self):
        return 'http://127.0.0.1:' + str(self.server.server_address[1])

    def __enter__(self):
        self.thread.start()
        return self

    def __exit__(self, *args):
        self.server.shutdown()
        self.server.server_close()

    def hooks(self, method):
        return [call for call in self.calls if call[0] == method]


def build_db(path):
    con = sqlite3.connect(str(path))
    con.execute('create table production_releases(project_slug text, publication_number integer, deploy_number integer, hostname text)')
    con.execute('create table project_publications(project_slug text, deploy_number integer, commit_sha text)')
    con.execute("insert into production_releases values('demo',16,16,'1016-p16-publication.cloudiff.duckdns.org')")
    con.execute("insert into project_publications values('demo',16,'4789e76563f8fb130c4170c7799fccf91bc0bb02')")
    con.commit()
    con.close()


SOURCE_HOST = {
    'id': 7,
    'domain_names': ['1016-p16-publication.cloudiff.duckdns.org'],
    'forward_scheme': 'http',
    'forward_host': '10.62.91.2',
    'forward_port': 18110,
    'certificate_id': 3,
    'ssl_forced': 1,
    'hsts_enabled': 0,
    'hsts_subdomains': 0,
    'http2_support': 1,
    'block_exploits': 1,
    'allow_websocket_upgrade': 1,
    'access_list_id': 0,
}


class CommitAliasTest(unittest.TestCase):
    def setUp(self):
        self.module = load_module(MODULE_PATH if MODULE_PATH.exists() else ALT_PATH)
        self.tmp = tempfile.TemporaryDirectory()
        self.db = Path(self.tmp.name) / 'portal.db'
        build_db(self.db)
        self.credentials = Path(self.tmp.name) / 'npm.env'
        self.module.DB = self.db
        self.module.CREDENTIALS = self.credentials

    def tearDown(self):
        self.tmp.cleanup()

    def write_credentials(self, url):
        self.credentials.write_text(
            'NPM_API_URL=' + url + '\nNPM_API_EMAIL=cloudif@example.test\nNPM_API_PASSWORD=secret\n'
        )

    def test_hostname_uses_public_number_and_seven_commit_chars(self):
        self.assertEqual(self.module.commit_hostname(16, '4789e76563f8'), '16-4789e76.cloudiff.duckdns.org')
        with self.assertRaises(ValueError):
            self.module.commit_hostname(16, 'xyz')

    def test_plan_copies_upstream_and_certificate(self):
        plan = self.module.alias_plan('1016-4789e76.cloudiff.duckdns.org', SOURCE_HOST, None)
        self.assertEqual(plan['action'], 'created')
        self.assertEqual(plan['payload']['forward_host'], '10.62.91.2')
        self.assertEqual(plan['payload']['forward_port'], 18110)
        self.assertEqual(plan['payload']['certificate_id'], 3)
        self.assertEqual(plan['payload']['domain_names'], ['1016-4789e76.cloudiff.duckdns.org'])
        with self.assertRaises(RuntimeError):
            self.module.alias_plan('1016-4789e76.cloudiff.duckdns.org', None, None)

    def test_plan_is_idempotent_and_updates_drift_only(self):
        created = self.module.alias_plan('1016-4789e76.cloudiff.duckdns.org', SOURCE_HOST, None)
        existing = dict(created['payload'], id=42)
        self.assertEqual(self.module.alias_plan('1016-4789e76.cloudiff.duckdns.org', SOURCE_HOST, existing)['action'], 'unchanged')
        drifted = dict(existing, forward_port=9)
        plan = self.module.alias_plan('1016-4789e76.cloudiff.duckdns.org', SOURCE_HOST, drifted)
        self.assertEqual(plan['action'], 'updated')
        self.assertEqual(plan['existingId'], 42)

    def test_ensure_creates_host_without_deleting_anything(self):
        with FakeNpm([dict(SOURCE_HOST)]) as npm:
            self.write_credentials(npm.url)
            result = self.module.commit_alias_ensure('demo', 16)
            self.assertEqual(result['hostname'], '1016-4789e76.cloudiff.duckdns.org')
            self.assertEqual(result['action'], 'created')
            self.assertEqual(result['hostId'], 99)
            self.assertEqual(result['upstream'], {'scheme': 'http', 'host': '10.62.91.2', 'port': 18110})
            self.assertEqual(len(npm.hooks('POST')), 2)
            self.assertEqual(npm.hooks('PUT'), [])
            self.assertEqual(npm.hooks('DELETE'), [])
            self.assertFalse(result['secretValuesIncluded'])

    def test_ensure_is_idempotent(self):
        with FakeNpm([dict(SOURCE_HOST)]) as npm:
            self.write_credentials(npm.url)
            self.module.commit_alias_ensure('demo', 16)
            created = [call for call in npm.hooks('POST') if call[1] == '/api/nginx/proxy-hosts']
            self.assertEqual(len(created), 1)
            npm.calls.clear()
            again = self.module.commit_alias_ensure('demo', 16)
            self.assertEqual(again['action'], 'unchanged')
            writes = [call for call in npm.hooks('POST') if call[1] != '/api/tokens']
            self.assertEqual(writes, [])
            self.assertEqual(npm.hooks('PUT'), [])

    def test_missing_credentials_fail_closed(self):
        with self.assertRaises(RuntimeError) as error:
            self.module.commit_alias_ensure('demo', 16)
        self.assertIn('npm_api_credentials_missing', str(error.exception))

    def test_hook_is_disabled_by_default(self):
        body = self.module.commit_alias_safe('demo', 16)
        self.assertFalse(body['enabled'])
        self.assertEqual(body['skipped'], 'feature_disabled')

    def test_hook_reports_error_without_raising(self):
        os.environ['CLOUDIF_COMMIT_ALIAS_ENABLED'] = '1'
        try:
            body = self.module.commit_alias_safe('demo', 16)
        finally:
            os.environ.pop('CLOUDIF_COMMIT_ALIAS_ENABLED', None)
        self.assertFalse(body['ok'])
        self.assertIn('npm_api_credentials_missing', body['error'])


if __name__ == '__main__':
    unittest.main()
