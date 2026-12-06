#!/usr/bin/env python3
"""Contract/behaviour tests for the T-091 deploy_number uniqueness guard."""
import sqlite3
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
PUB = ROOT / 'components/control-plane/srv/cloudif/lib/cloudif_portal_publications.py'
SOURCE = PUB.read_text(encoding='utf-8')


def extract(name):
    marker = 'def ' + name + '('
    start = SOURCE.find(marker)
    if start < 0:
        raise AssertionError('missing function ' + name)
    end = SOURCE.find('\ndef ', start + 1)
    if end < 0:
        end = len(SOURCE)
    namespace = {'sqlite3': sqlite3}
    exec(SOURCE[start:end], namespace)  # noqa: S102 - extracted, reviewed helper only
    return namespace[name]


def region(name, source=SOURCE):
    start = source.find('def ' + name + '(')
    if start < 0:
        raise AssertionError('missing function region ' + name)
    end = source.find('\ndef ', start + 1)
    return source[start:end if end >= 0 else len(source)]


next_publication = extract('_next_publication')
assert_unique = extract('_assert_unique_deploy_number')


def memory_db():
    con = sqlite3.connect(':memory:')
    con.row_factory = sqlite3.Row
    con.executescript('''
    CREATE TABLE production_releases(id INTEGER PRIMARY KEY, project_slug TEXT, publication_number INTEGER, candidate_number INTEGER, deploy_number INTEGER);
    CREATE TABLE project_publications(id INTEGER PRIMARY KEY, project_slug TEXT, deploy_number INTEGER, status TEXT);
    CREATE TABLE publication_jobs(id INTEGER PRIMARY KEY, project_slug TEXT, operation TEXT, publication_number INTEGER);
    CREATE TABLE production_activation_requests(id INTEGER PRIMARY KEY, project_slug TEXT, publication_number INTEGER);
    CREATE TABLE publication_number_reservations(id INTEGER PRIMARY KEY, project_slug TEXT, publication_number INTEGER);
    CREATE TABLE publication_candidates(id INTEGER PRIMARY KEY, project_slug TEXT, candidate_number INTEGER, deploy_number INTEGER, status TEXT);
    ''')
    return con


class NextPublicationTests(unittest.TestCase):
    def test_empty_history_starts_at_one(self):
        con = memory_db()
        self.assertEqual(next_publication(con, 'cadales'), 1)

    def test_deploy_numbers_of_candidates_and_releases_are_respected(self):
        con = memory_db()
        con.execute("insert into project_publications(project_slug,deploy_number,status) values('cadales',5,'published')")
        con.execute("insert into publication_candidates(project_slug,candidate_number,deploy_number,status) values('cadales',7,7,'homologated')")
        con.execute("insert into production_releases(project_slug,publication_number,candidate_number,deploy_number) values('cadales',6,6,6)")
        self.assertEqual(next_publication(con, 'cadales'), 8)

    def test_other_projects_do_not_interfere(self):
        con = memory_db()
        con.execute("insert into publication_candidates(project_slug,candidate_number,deploy_number,status) values('other',9,9,'homologated')")
        self.assertEqual(next_publication(con, 'cadales'), 1)


class UniqueDeployNumberTests(unittest.TestCase):
    def test_unique_number_is_accepted(self):
        con = memory_db()
        con.execute("insert into publication_candidates(project_slug,candidate_number,deploy_number,status) values('cadales',4,4,'homologated')")
        result = assert_unique(con, 'cadales', 4, 4)
        self.assertTrue(result['ok'])
        self.assertEqual(result['deploy_number'], 4)

    def test_conflicting_active_candidate_is_rejected(self):
        con = memory_db()
        con.execute("insert into publication_candidates(project_slug,candidate_number,deploy_number,status) values('cadales',7,7,'awaiting_homologation')")
        with self.assertRaises(RuntimeError):
            assert_unique(con, 'cadales', 7, 4)

    def test_rejected_candidate_does_not_block(self):
        con = memory_db()
        con.execute("insert into publication_candidates(project_slug,candidate_number,deploy_number,status) values('cadales',7,7,'rejected')")
        self.assertTrue(assert_unique(con, 'cadales', 7, 4)['ok'])

    def test_conflicting_release_is_rejected(self):
        con = memory_db()
        con.execute("insert into production_releases(project_slug,publication_number,candidate_number,deploy_number) values('cadales',5,5,7)")
        with self.assertRaises(RuntimeError):
            assert_unique(con, 'cadales', 7, 4)

    def test_invalid_deploy_number_is_rejected(self):
        con = memory_db()
        with self.assertRaises(RuntimeError):
            assert_unique(con, 'cadales', 0, 4)


class WiringTests(unittest.TestCase):
    def test_publish_flow_calls_the_guard(self):
        body = region('publish_homologated_candidate')
        self.assertIn('_assert_unique_deploy_number(con,slug,int(candidate[\'deploy_number\'])', body)

    def test_allocation_considers_candidate_deploy_numbers(self):
        self.assertIn("max(deploy_number),0) from publication_candidates", region('_next_publication'))

    def test_allocation_considers_release_deploy_numbers(self):
        self.assertIn("max(deploy_number),0) from production_releases", region('_next_publication'))


if __name__ == '__main__':
    unittest.main()
