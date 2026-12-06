import importlib.util
import sqlite3
import sys
import tempfile
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
LIB = ROOT / "components/control-plane/srv/cloudif/lib"
sys.path.insert(0, str(LIB))


class RollbackGuardTest(unittest.TestCase):
    def setUp(self):
        spec = importlib.util.spec_from_file_location("rollback_module", LIB / "cloudif_portal_publications.py")
        self.module = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(self.module)
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.db = Path(self.tmp.name) / "portal.db"
        self.module.DB = self.db
        con = sqlite3.connect(self.db)
        con.executescript(
            """
            create table projects(slug text primary key,owner text,created_by text,tenant text);
            create table project_acl(id integer primary key autoincrement,slug text,subject_type text,subject text);
            insert into projects values('demo','alice','alice','t');
            insert into project_acl(slug,subject_type,subject) values('demo','user','alice');
            """
        )
        con.commit()
        con.close()

    def seed_release(self, number=3, active=0):
        con = sqlite3.connect(self.db)
        self.module._ensure_schema(con)
        con.execute(
            "insert into production_releases(project_slug,public_number,publication_number,candidate_number,deploy_number,"
            "stage_code,hostname,stable_hostname,artifact_image_id,status,is_active,environment_revision,environment_digest,created_by,created_at)"
            " values('demo',1001,?,?,?,?,?,?,'img','published',?,0,?,'alice','2026-12-01T00:00:00Z')",
            (number, number, number, "P%d" % number,
             "1001-p%d-publication.cloudiff.duckdns.org" % number,
             "1001.cloudiff.duckdns.org", active, "a" * 64),
        )
        con.commit()
        con.close()

    def test_non_owner_cannot_rollback(self):
        self.seed_release()
        with self.assertRaises(PermissionError):
            self.module.rollback_publication("demo", 3, {"username": "bob", "groups": [], "admin": False})

    def test_missing_publication_is_rejected(self):
        with self.assertRaises(ValueError):
            self.module.rollback_publication("demo", 9, {"username": "alice", "groups": [], "admin": False})

    def test_active_publication_is_idempotent_without_external_calls(self):
        self.seed_release(active=1)
        result = self.module.rollback_publication("demo", 3, {"username": "alice", "groups": [], "admin": False})
        self.assertTrue(result.get("idempotent"))
        self.assertTrue(result.get("alreadyActive"))

    def test_history_prepare_rejects_active_publication(self):
        self.seed_release(active=1)
        with self.assertRaises(ValueError):
            self.module.enqueue_history_prepare("demo", 3, {"username": "alice", "groups": [], "admin": False})

    def test_history_prepare_requires_owner(self):
        self.seed_release(active=0)
        with self.assertRaises(PermissionError):
            self.module.enqueue_history_prepare("demo", 3, {"username": "bob", "groups": [], "admin": False})


if __name__ == "__main__":
    unittest.main()
