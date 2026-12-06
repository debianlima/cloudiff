import importlib.util
import json
import sqlite3
import tempfile
import unittest
from contextlib import ExitStack
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import patch

ROOT = Path(__file__).resolve().parents[2]
MODULE_PATH = ROOT / "components/control-plane/srv/cloudif/lib/cloudif_portal_publications.py"
DIGEST = "a" * 64
OTHER_DIGEST = "b" * 64
COMMIT = "c" * 40


class PublicationArtifactContractTest(unittest.TestCase):
    def setUp(self):
        spec = importlib.util.spec_from_file_location("publication_artifact_contract", MODULE_PATH)
        self.module = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(self.module)
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.db = Path(self.tmp.name) / "portal.db"
        self.module.DB = self.db
        self.user = {"username": "alice", "groups": ["CloudIF-Tenants-Admin"], "admin": True}
        with sqlite3.connect(self.db) as con:
            con.executescript("""
                create table projects(slug text primary key, owner text, created_by text, tenant text);
                create table project_acl(slug text, subject_type text, subject text);
                insert into projects values('demo', 'alice', 'alice', '');
            """)
            self.module._ensure_schema(con)
            con.execute("insert into project_public_ids values('demo',1999,'now','now')")
        self.stack = ExitStack()
        self.addCleanup(self.stack.close)
        self.stack.enter_context(patch("socket.socket.connect", side_effect=AssertionError("Unexpected network call")))
        self.post = self.stack.enter_context(patch.object(self.module, "_post", side_effect=AssertionError("Unexpected mutation")))
        self.stack.enter_context(patch.object(self.module, "_clients", return_value=("http://fixture.invalid", "", "")))
        self.stack.enter_context(patch.object(self.module, "_bearer_json", side_effect=AssertionError("Unexpected executor call")))

    def candidate(self, number=3, digest=DIGEST, runtime=None, status="homologated"):
        metadata = runtime if runtime is not None else {
            "runtimeKind": "compose-snapshot", "composeSnapshotId": "snap_" + "d" * 24,
            "snapshotDigest": digest, "homologationDeploymentId": "dep_" + "e" * 24,
            "sameInstancePromotionRequired": True,
        }
        with sqlite3.connect(self.db) as con:
            con.execute("""insert into publication_candidates(
                project_slug,public_number,candidate_number,deploy_number,preview_generation,
                stage_code,hostname,status,parent_commit,commit_sha,artifact_image_id,
                runtime_diff_json,created_by,created_at)
                values(?,?,?,?,?,?,?,?,?,?,?,?,?,?)""",
                ("demo", 1999, number, number, 1, "H" + str(number),
                 "1999-h" + str(number) + "-homologation.cloudiff.duckdns.org", status,
                 COMMIT, COMMIT, "sha256:" + digest, json.dumps(metadata), "alice", "now"))
        return metadata

    def release(self, number, digest, active):
        metadata = self.candidate(number, digest, status="published")
        detail = {**metadata, "sourceCommit": COMMIT, "sourceBranch": "main",
                  "privateSpec": {"fixtureOnly": "do-not-export"}}
        with sqlite3.connect(self.db) as con:
            con.execute("""insert into production_releases(
                project_slug,public_number,publication_number,candidate_number,deploy_number,
                stage_code,hostname,stable_hostname,artifact_image_id,status,is_active,created_by,created_at)
                values(?,?,?,?,?,?,?,?,?,'published',?,?,?)""",
                ("demo", 1999, number, number, number, "P" + str(number),
                 "1999-p" + str(number) + "-publication.cloudiff.duckdns.org",
                 "1999.cloudiff.duckdns.org", "sha256:" + digest, active, "alice", "now"))
            con.execute("""insert into project_publications(
                project_slug,public_number,deploy_number,version,commit_sha,stable_hostname,
                version_hostname,status,is_active,created_by,created_at,detail_json)
                values(?,?,?,?,?,?,?,'published',?,?,?,?)""",
                ("demo", 1999, number, "P" + str(number), COMMIT, "1999.cloudiff.duckdns.org",
                 "1999-p" + str(number) + "-publication.cloudiff.duckdns.org",
                 active, "alice", "now", json.dumps(detail)))

    def test_compose_digest_mismatch_fails_before_preflight_or_remote_effects(self):
        self.candidate(runtime={"runtimeKind": "compose-snapshot",
                               "composeSnapshotId": "snap_" + "d" * 24,
                               "snapshotDigest": OTHER_DIGEST,
                               "homologationDeploymentId": "dep_" + "e" * 24,
                               "sameInstancePromotionRequired": True})
        with patch.object(self.module, "_compose_publication_preflight", side_effect=RuntimeError("preflight-must-not-run")) as preflight:
            with self.assertRaisesRegex(RuntimeError, "snapshot Compose não confere"):
                self.module.publish_homologated_candidate("demo", 3, self.user, publication_number=4)
            preflight.assert_not_called()
        self.post.assert_not_called()
        with sqlite3.connect(self.db) as con:
            self.assertEqual(con.execute("select count(*) from production_releases").fetchone()[0], 0)
            self.assertEqual(con.execute("select status from publication_candidates").fetchone()[0], "homologated")

    def test_matching_compose_digest_advances_to_preflight_without_bypass(self):
        self.candidate()
        with patch.object(self.module, "_compose_publication_preflight", side_effect=RuntimeError("preflight-boundary")) as preflight:
            with self.assertRaisesRegex(RuntimeError, "preflight-boundary"):
                self.module.publish_homologated_candidate("demo", 3, self.user, publication_number=4)
            preflight.assert_called_once()
        self.post.assert_not_called()

    def test_legacy_runtime_digest_mismatch_never_publishes_route(self):
        self.candidate(runtime={})
        config = SimpleNamespace(
            environment_summary=lambda *args: {"valid": True, "environmentRevision": 1, "environmentDigest": DIGEST},
            execution_environment=lambda *args: {"values": {}, "environmentRevision": 1, "environmentDigest": DIGEST})
        self.post.side_effect = [
            (200, {"ok": True, "artifactImageId": "sha256:" + OTHER_DIGEST}),
            AssertionError("Unexpected route mutation"),
        ]
        with patch.object(self.module, "_publication_config", return_value=config):
            with self.assertRaisesRegex(RuntimeError, "digest publicado não corresponde"):
                self.module.publish_homologated_candidate("demo", 3, self.user, publication_number=4)
        self.assertEqual(self.post.call_count, 1)
        self.assertTrue(self.post.call_args.args[0].endswith("/komodo/publication/release"))
        with sqlite3.connect(self.db) as con:
            self.assertEqual(con.execute("select count(*) from production_releases").fetchone()[0], 0)

    def test_release_api_keeps_active_and_archived_identity_separate(self):
        self.release(3, DIGEST, 1)
        self.release(2, OTHER_DIGEST, 0)
        with patch.object(self.module, "preview_status", return_value={"configured": False}), \
             patch.object(self.module, "_historical_release_runtime_state", return_value={"state": "fixture"}):
            result = self.module.release_flow_status("demo", self.user)
        releases = result["releases"]
        self.assertEqual([r["stage_code"] for r in releases], ["P3", "P2"])
        self.assertEqual([r["artifact_image_id"] for r in releases], ["sha256:" + DIGEST, "sha256:" + OTHER_DIGEST])
        self.assertEqual([r["runtime"]["snapshotDigest"] for r in releases], [DIGEST, OTHER_DIGEST])
        self.assertEqual([r["runtime"]["sourceCommit"] for r in releases], [COMMIT, COMMIT])
        self.assertNotIn("privateSpec", json.dumps(releases))
        self.assertNotIn("do-not-export", json.dumps(releases))
        self.post.assert_not_called()

    def test_release_api_denies_unrelated_principal(self):
        self.release(3, DIGEST, 1)
        with self.assertRaisesRegex(PermissionError, "sem permissão"):
            self.module.release_flow_status("demo", {"username": "mallory", "groups": [], "admin": False})
        self.post.assert_not_called()


if __name__ == "__main__":
    unittest.main()
