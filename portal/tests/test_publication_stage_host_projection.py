#!/usr/bin/env python3
"""Tests for the T-091 stage-host projection in the NPM publisher agent."""
import importlib.util
import os
import unittest
from pathlib import Path
from unittest import mock

ROOT = Path(__file__).resolve().parents[2]
AGENT_PATH = ROOT / 'components' / 'proxy' / 'usr' / 'local' / 'sbin' / 'cloudif-npm-publisher-agent.py'
SPEC = importlib.util.spec_from_file_location('cloudif_npm_publisher_agent', AGENT_PATH)
agent = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(agent)

STAGE_HOST = '1022-p9-publication.cloudiff.duckdns.org'
LEGACY_HOST = '1022-d9.cloudiff.duckdns.org'


def empty_state():
    return {'projects': {}, 'stages': {}, 'aliases': {}}


class ProjectionHelperTests(unittest.TestCase):
    def test_stage_name_and_host(self):
        self.assertEqual(agent.publication_stage_name(1022, 9), '1022-p9-publication')
        self.assertEqual(agent.publication_stage_host(1022, 9), STAGE_HOST)

    def test_projection_prefers_recorded_host(self):
        self.assertEqual(agent.version_projection_host(1022, 9, {'host': STAGE_HOST}), STAGE_HOST)

    def test_projection_rejects_foreign_host(self):
        self.assertEqual(agent.version_projection_host(1022, 9, {'host': 'evil.example'}), LEGACY_HOST)

    def test_stage_hosts_flag_defaults_off(self):
        with mock.patch.dict(os.environ, {'CLOUDIF_PUBLICATION_STAGE_HOSTS': '0'}):
            self.assertFalse(agent.stage_hosts_enabled())

    def test_stage_hosts_flag_enabled(self):
        with mock.patch.dict(os.environ, {'CLOUDIF_PUBLICATION_STAGE_HOSTS': '1'}):
            self.assertTrue(agent.stage_hosts_enabled())


class EnsureVersionTests(unittest.TestCase):
    def setUp(self):
        self.state = empty_state()
        patches = [
            mock.patch.object(agent, 'ensure_cert', lambda name, domains: name),
            mock.patch.object(agent, 'cert_exists', lambda name: False),
            mock.patch.object(agent, 'cert_covers', lambda name, domains: False),
        ]
        for patcher in patches:
            patcher.start()
        self.addCleanup(lambda: [patcher.stop() for patcher in patches])

    def test_legacy_projection_without_publication(self):
        info = agent.ensure_version(self.state, 1022, 9)
        self.assertEqual(info['projection'], 'deploy')
        self.assertEqual(info['version_url'], 'https://' + LEGACY_HOST + '/')
        self.assertEqual(self.state['projects']['1022']['versions']['9']['projection'], 'deploy')

    def test_stage_projection_uses_pm_host(self):
        info = agent.ensure_version(self.state, 1022, 9, 9)
        self.assertEqual(info['projection'], 'stage')
        self.assertEqual(info['stage_code'], 'P9')
        self.assertEqual(info['version_url'], 'https://' + STAGE_HOST + '/')
        record = self.state['projects']['1022']['versions']['9']
        self.assertEqual(record['host'], STAGE_HOST)
        self.assertEqual(record['projection'], 'stage')

    def test_invalid_publication_is_rejected(self):
        with self.assertRaises(ValueError):
            agent.ensure_version(self.state, 1022, 9, 'x')


class PublishTests(unittest.TestCase):
    def setUp(self):
        self.state = empty_state()
        self.rendered = []
        self.patches = [
            mock.patch.object(agent, 'ensure_cert', lambda name, domains: name),
            mock.patch.object(agent, 'cert_exists', lambda name: False),
            mock.patch.object(agent, 'cert_covers', lambda name, domains: False),
            mock.patch.object(agent, 'render', lambda state: self.rendered.append(True)),
            mock.patch.object(agent, 'load_state', lambda: self.state),
            mock.patch.object(agent, 'save_state', lambda state: None),
        ]
        for patcher in self.patches:
            patcher.start()
        self.addCleanup(lambda: [patcher.stop() for patcher in self.patches])

    def test_publish_requires_publication_when_stage_hosts_enabled(self):
        with mock.patch.dict(os.environ, {'CLOUDIF_PUBLICATION_STAGE_HOSTS': '1'}):
            with self.assertRaises(ValueError):
                agent.publish({'public_number': 1022, 'deploy_number': 9, 'alias': ''})
        self.assertEqual(self.state['projects'], {})

    def test_publish_uses_stage_host_when_enabled(self):
        with mock.patch.dict(os.environ, {'CLOUDIF_PUBLICATION_STAGE_HOSTS': '1'}):
            result = agent.publish({'public_number': 1022, 'deploy_number': 9, 'publication_number': 9, 'alias': 'cadales'})
        self.assertEqual(result['projection'], 'stage')
        self.assertEqual(result['version_url'], 'https://' + STAGE_HOST + '/')
        project = self.state['projects']['1022']
        self.assertEqual(project['active_deploy'], 9)
        self.assertEqual(project['versions']['9']['host'], STAGE_HOST)
        alias_record = self.state['aliases']['cadales']['versions']['9']
        self.assertEqual(alias_record['host'], STAGE_HOST)
        self.assertTrue(self.rendered)

    def test_publish_keeps_legacy_projection_when_flag_off(self):
        with mock.patch.dict(os.environ, {'CLOUDIF_PUBLICATION_STAGE_HOSTS': '0'}):
            result = agent.publish({'public_number': 1022, 'deploy_number': 9, 'alias': ''})
        self.assertEqual(result['projection'], 'deploy')
        self.assertEqual(result['version_url'], 'https://' + LEGACY_HOST + '/')
        self.assertEqual(self.state['projects']['1022']['versions']['9']['projection'], 'deploy')

    def test_alias_version_target_uses_stage_host(self):
        with mock.patch.dict(os.environ, {'CLOUDIF_PUBLICATION_STAGE_HOSTS': '1'}):
            agent.publish({'public_number': 1022, 'deploy_number': 9, 'publication_number': 9, 'alias': 'cadales'})
            alias_record = self.state['aliases']['cadales']['versions']['9']
        self.assertEqual(alias_record['host'], STAGE_HOST)
        self.assertNotIn('d9', alias_record['host'])


if __name__ == '__main__':
    unittest.main()
