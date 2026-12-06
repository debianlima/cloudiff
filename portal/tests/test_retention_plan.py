import importlib.util
import json
import sqlite3
import tempfile
import unittest
from datetime import datetime, timedelta, timezone
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
MODULE_PATH = ROOT / "components/control-plane/srv/cloudif/lib/cloudif_portal_publications.py"


def iso(days_ago):
    return (datetime.now(timezone.utc) - timedelta(days=days_ago)).strftime("%Y-%m-%dT%H:%M:%SZ")


class RetentionPlanTest(unittest.TestCase):
    def setUp(self):
        spec = importlib.util.spec_from_file_location("retention_plan_module", MODULE_PATH)
        self.module = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(self.module)
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.db = Path(self.tmp.name) / "portal.db"
        self.module.DB = self.db
        with sqlite3.connect(self.db) as con:
            con.executescript("""
                create table projects(slug text primary key, owner text, created_by text, tenant text);
                insert into projects values('demo','alice','alice','');
                insert into projects values('other','bob','bob','');
            """)
            self.module._ensure_schema(con)
            for slug, public in (("demo", 1999), ("other", 1998)):
                con.execute("insert into project_public_ids values(?,?,'now','now')", (slug, public))
            releases = [
                ("demo", 10, 10, 130, "snap_" + "a" * 24, 0),
                ("demo", 11, 11, 100, "snap_" + "b" * 24, 0),
                ("demo", 12, 12, 10, "snap_" + "c" * 24, 0),
                ("demo", 13, 13, 1, "snap_" + "d" * 24, 1),
                ("demo", 9, 9, 120, "", 0),
                ("other", 5, 5, 200, "snap_" + "e" * 24, 0),
            ]
            for slug, number, deploy, age, snapshot, active in releases:
                con.execute("""insert into production_releases(project_slug,public_number,publication_number,
                    candidate_number,deploy_number,stage_code,hostname,stable_hostname,artifact_image_id,
                    status,is_active,created_by,created_at)
                    values(?,?,?,?,?,?,?,?,?,'published',?,?,?)""",
                    (slug, public if slug == "demo" else 1998, number, number, deploy,
                     "P" + str(number), f"{public}-p{number}-publication.cloudiff.duckdns.org",
                     f"{public}.cloudiff.duckdns.org", "sha256:" + "f" * 64, active, "alice", iso(age)))
                detail = {"runtimeKind": "compose-snapshot",
                          "composeSnapshotId": snapshot, "snapshotDigest": "e" * 64} if snapshot else {}
                con.execute("""insert into project_publications(project_slug,public_number,deploy_number,
                    version,commit_sha,stable_hostname,version_hostname,status,is_active,created_by,
                    created_at,detail_json) values(?,?,?,?,?,?,?,'published',?,?,?,?)""",
                    (slug, public if slug == "demo" else 1998, deploy, "P" + str(number), "a" * 40,
                     f"{public}.cloudiff.duckdns.org",
                     f"{public}-p{number}-publication.cloudiff.duckdns.org",
                     active, "alice", iso(age), json.dumps(detail)))

    def test_plan_selects_only_expired_unprotected_versions(self):
        plan = self.module.retention_plan("demo", retention_days=90)
        self.assertTrue(plan["ok"])
        self.assertTrue(plan["dryRun"])
        self.assertEqual(plan["deleted"], 0)
        candidates = [item["publicationNumber"] for item in plan["candidates"]]
        self.assertEqual(candidates, [10, 11])
        protected = {item["publicationNumber"]: item["protectedReason"] for item in plan["protected"]}
        self.assertEqual(protected[13], "active")
        self.assertEqual(protected[12], "previous")
        self.assertEqual(protected[9], "without_artifact")

    def test_plan_reports_age_and_artifact_identity(self):
        plan = self.module.retention_plan("demo", retention_days=90)
        item = plan["candidates"][0]
        self.assertEqual(item["publicationNumber"], 10)
        self.assertGreaterEqual(item["ageDays"], 90)
        self.assertEqual(item["artifact"]["snapshotId"], "snap_" + "a" * 24)

    def test_plan_is_global_by_default_and_never_mutates(self):
        with sqlite3.connect(self.db) as con:
            before = con.execute("select count(*) from production_releases").fetchone()[0]
        plan = self.module.retention_plan(retention_days=90)
        after = sqlite3.connect(self.db).execute("select count(*) from production_releases").fetchone()[0]
        self.assertEqual(before, after)
        self.assertEqual(plan["deleted"], 0)
        slugs = sorted({item["project"] for item in plan["candidates"]})
        self.assertEqual(slugs, ["demo", "other"])

    def test_custom_window_moves_candidate(self):
        plan = self.module.retention_plan("demo", retention_days=120)
        self.assertEqual([i["publicationNumber"] for i in plan["candidates"]], [10])
        plan = self.module.retention_plan("demo", retention_days=105)
        self.assertEqual([i["publicationNumber"] for i in plan["candidates"]], [10])


if __name__ == "__main__":
    unittest.main()
