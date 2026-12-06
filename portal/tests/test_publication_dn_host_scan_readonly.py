#!/usr/bin/env python3
"""Tests for the read-only dN publication host scan (T-091)."""
import importlib.util
import json
import tempfile
import unittest
from pathlib import Path

SCRIPT = Path(__file__).resolve().parents[2] / 'scripts' / 'audit-publication-dn-hosts-readonly.py'
SPEC = importlib.util.spec_from_file_location('publication_dn_scan', SCRIPT)
scan = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(scan)

STATE = {
    'projects': {
        '1022': {'active_deploy': 9, 'versions': {'8': {'cert': 'x'}, '9': {'cert': 'y'}}},
        'bogus': {'active_deploy': 1, 'versions': {'1': {}}},
    },
    'aliases': {
        'cadales': {'public_number': 1022, 'active_deploy': 9, 'versions': {'9': {}}},
    },
}


class ScanStateTests(unittest.TestCase):
    def test_projected_dn_hosts_are_derived_from_state(self):
        hosts = [item['host'] for item in scan.scan_state(STATE)]
        self.assertIn('1022-d9.cloudiff.duckdns.org', hosts)
        self.assertIn('1022-d8.cloudiff.duckdns.org', hosts)

    def test_alias_version_host_is_included(self):
        hosts = [item['host'] for item in scan.scan_state(STATE)]
        self.assertIn('9.cadales.cloudiff.duckdns.org', hosts)

    def test_orphan_version_is_flagged(self):
        items = {item['host']: item for item in scan.scan_state(STATE)}
        self.assertTrue(items['1022-d8.cloudiff.duckdns.org']['orphan_version'])
        self.assertFalse(items['1022-d9.cloudiff.duckdns.org']['orphan_version'])

    def test_non_integer_identifiers_are_ignored(self):
        hosts = [item['host'] for item in scan.scan_state(STATE)]
        self.assertFalse([host for host in hosts if 'bogus' in host])
        self.assertEqual(scan.scan_state({'projects': {'1;rm': {}}}), [])
        self.assertEqual(scan.scan_state(None), [])


class ReportTests(unittest.TestCase):
    def test_502_is_alerted(self):
        report = scan.build_report(STATE, lambda host: {'http_status': 502, 'reachable': True, 'error': ''})
        self.assertEqual(report['with_502'], report['total'])
        self.assertEqual(report['dead_projections'], report['total'])

    def test_healthy_host_has_no_alert(self):
        report = scan.build_report(STATE, lambda host: {'http_status': 200, 'reachable': True, 'error': ''})
        self.assertEqual(report['with_502'], 0)
        self.assertEqual(report['dead_projections'], 0)

    def test_unreachable_host_is_dead_projection(self):
        report = scan.build_report(STATE, lambda host: {'http_status': None, 'reachable': False, 'error': 'URLError'})
        self.assertEqual(report['dead_projections'], report['total'])
        self.assertEqual(report['with_502'], 0)

    def test_report_is_read_only_and_sanitized(self):
        report = scan.build_report(STATE, None)
        self.assertEqual(report['schema'], 'publication-dn-hosts-readonly/1')
        self.assertTrue(report['no_mutation'])
        self.assertTrue(report['state_read_only'])
        self.assertFalse(report['secrets_printed'])
        self.assertFalse(report['tls_verified'])
        text = json.dumps(report)
        self.assertNotIn('PRIVATE', text)
        self.assertNotIn('foreignhost', text)


class StateLoadingTests(unittest.TestCase):
    def test_missing_state_is_a_read_only_block(self):
        missing = Path(tempfile.gettempdir()) / 'pgh-dn-scan-missing-state-for-tests.json'
        state, status = scan.load_state(missing)
        self.assertIsNone(state)
        self.assertEqual(status, 'BLOCKED_STATE_MISSING')
        self.assertFalse(missing.exists())

    def test_invalid_state_is_rejected(self):
        handle = Path(tempfile.gettempdir()) / 'pgh-dn-scan-invalid-state-for-tests.json'
        handle.write_text('[]', encoding='utf-8')
        try:
            state, status = scan.load_state(handle)
        finally:
            handle.unlink()
        self.assertIsNone(state)
        self.assertEqual(status, 'BLOCKED_STATE_INVALID')

    def test_probe_request_sends_no_credentials(self):
        source = SCRIPT.read_text(encoding='utf-8')
        self.assertNotIn('Authorization', source)
        self.assertNotIn('Cookie', source)


if __name__ == '__main__':
    unittest.main()
