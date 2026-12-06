import importlib.util
import json
import sqlite3
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

ROOT = Path(__file__).resolve().parents[2]
MODULE_PATH = ROOT / "components/control-plane/srv/cloudif/lib/cloudif_portal_publications.py"
CURRENT_DEP = "dep_" + "2" * 24
HIST_DEP = "dep_" + "1" * 24
NEW_DEP = "dep_" + "3" * 24
SNAPSHOT = "snap_" + "4" * 24
SNAPSHOT_DIGEST = "5" * 64
CURRENT_DIGEST = "6" * 64
HIST_DIGEST = "7" * 64


class PortalAppOnlyRehydrationTest(unittest.TestCase):
    def setUp(self):
        spec = importlib.util.spec_from_file_location("portal_app_only_rehydrate", MODULE_PATH)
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
            """)
            self.module._ensure_schema(con)
            con.execute("insert into project_public_ids values('demo',1999,'now','now')")
            con.execute("""insert into production_releases(project_slug,public_number,publication_number,
                candidate_number,deploy_number,stage_code,hostname,stable_hostname,artifact_image_id,
                status,is_active,environment_digest,created_by,created_at)
                values('demo',1999,16,16,18,'P16','1999-p16-publication.cloudiff.duckdns.org',
                '1999.cloudiff.duckdns.org','sha256:%s','published',1,'%s','alice','now')"""
                % ("a" * 64, CURRENT_DIGEST))
            con.execute("""insert into project_publications(project_slug,public_number,deploy_number,
                version,commit_sha,stable_hostname,version_hostname,status,is_active,created_by,
                created_at,detail_json) values('demo',1999,18,'P16','c'*40,
                '1999.cloudiff.duckdns.org','1999-p16-publication.cloudiff.duckdns.org','published',1,
                'alice','now',?)""",
                (json.dumps({"runtimeKind": "compose-snapshot",
                             "composeSnapshotId": "snap_" + "e" * 24,
                             "productionDeploymentId": CURRENT_DEP}),))
        with sqlite3.connect(self.db) as con:
            con.execute("""insert into production_releases(project_slug,public_number,publication_number,
                candidate_number,deploy_number,stage_code,hostname,stable_hostname,artifact_image_id,
                status,is_active,environment_digest,created_by,created_at)
                values('demo',1999,15,15,15,'P15','1999-p15-publication.cloudiff.duckdns.org',
                '1999.cloudiff.duckdns.org','sha256:%s','published',0,'%s','alice','now')"""
                % ("b" * 64, HIST_DIGEST))
            con.execute("""insert into project_publications(project_slug,public_number,deploy_number,
                version,commit_sha,stable_hostname,version_hostname,status,is_active,created_by,
                created_at,detail_json) values('demo',1999,15,'P15','d'*40,
                '1999.cloudiff.duckdns.org','1999-p15-publication.cloudiff.duckdns.org','published',0,
                'alice','now',?)""",
                (json.dumps({"runtimeKind": "compose-snapshot", "composeSnapshotId": SNAPSHOT,
                             "snapshotDigest": SNAPSHOT_DIGEST,
                             "productionDeploymentId": HIST_DEP}),))
        self.row = {"deploy_number": 15, "environment_digest": HIST_DIGEST,
                    "stage_code": "P15", "hostname": "1999-p15-publication.cloudiff.duckdns.org"}
        self.detail = {"runtimeKind": "compose-snapshot", "composeSnapshotId": SNAPSHOT,
                       "snapshotDigest": SNAPSHOT_DIGEST,
                       "productionDeploymentId": HIST_DEP}
        self.calls = []

    def fake_bearer(self, method, url, token, payload=None, timeout=120):
        self.calls.append({"method": method, "url": url, "payload": payload, "timeout": timeout})
        if url.endswith("/runtime-state?environment=production"):
            return 200, {"ok": True, "projectSlug": "demo", "environment": "production",
                         "count": 1, "states": [{"deploymentId": CURRENT_DEP,
                                                  "status": "running",
                                                  "environmentDigest": CURRENT_DIGEST}]}
        if "/v1/deployments/dep_" in url and "rehydrate" not in url:
            return 200, {"ok": True, "deployment_id": HIST_DEP, "status": "inactive",
                         "variables_digest": HIST_DIGEST}
        if url.endswith("/v1/compose-snapshots/rehydrate-application-current-database"):
            return 200, {"ok": True, "deployment_id": payload["deployment_id"],
                         "project_slug": payload["project_slug"],
                         "environment": "production", "snapshot_id": payload["snapshot_id"],
                         "snapshot_digest": payload["snapshot_digest"], "status": "running",
                         "applicationOnly": True, "currentDatabaseReused": True,
                         "historicalDatabaseRestored": False, "services": 1,
                         "currentDatabaseDeploymentId": payload["current_deployment_id"]}
        raise AssertionError(url)

    def call(self, detail=None, row=None):
        with patch.object(self.module, "_bearer_json", side_effect=self.fake_bearer), \
             patch.object(self.module, "_executor_runtime_client", return_value=("http://executor", "token")):
            return self.module._rehydrate_historical_compose_runtime(
                "demo", 15, row or self.row, detail or self.detail)

    def rehydrate_call(self):
        return next(call for call in self.calls
                    if "rehydrate-application-current-database" in call["url"])

    def test_uses_app_only_endpoint_with_current_production_identity(self):
        result = self.call()
        self.assertTrue(result["applicationOnly"])
        payload = self.rehydrate_call()["payload"]
        self.assertEqual(payload["restore_mode"], "application_only_current_database")
        self.assertEqual(payload["current_deployment_id"], CURRENT_DEP)
        self.assertEqual(payload["current_environment_digest"], CURRENT_DIGEST)
        self.assertTrue(any(call["url"].endswith("/v1/deployments/" + HIST_DEP) for call in self.calls))
        self.assertEqual(payload["historical_environment_digest"], HIST_DIGEST)
        self.assertEqual(payload["application_service"], "app")
        self.assertEqual(payload["current_database_service"], "db")
        self.assertFalse(any("rehydrate-historical" in call["url"] for call in self.calls))

    def test_rejects_response_that_restored_historical_database(self):
        def tampered(method, url, token, payload=None, timeout=120):
            status, body = self.fake_bearer(method, url, token, payload, timeout)
            if "rehydrate-application-current-database" in url:
                body = dict(body, historicalDatabaseRestored=True)
            return status, body
        with patch.object(self.module, "_bearer_json", side_effect=tampered), \
             patch.object(self.module, "_executor_runtime_client", return_value=("http://executor", "token")):
            with self.assertRaisesRegex(RuntimeError, "banco histórico"):
                self.module._rehydrate_historical_compose_runtime("demo", 15, self.row, self.detail)

    def test_requires_active_production_before_rehydration(self):
        with sqlite3.connect(self.db) as con:
            con.execute("update production_releases set is_active=0")
            con.execute("update project_publications set is_active=0")
        with patch.object(self.module, "_bearer_json", side_effect=self.fake_bearer), \
             patch.object(self.module, "_executor_runtime_client", return_value=("http://executor", "token")):
            with self.assertRaisesRegex(RuntimeError, "Produção ativa"):
                self.module._rehydrate_historical_compose_runtime("demo", 15, self.row, self.detail)
        self.assertFalse(any("rehydrate" in call["url"] for call in self.calls))

    def test_rejects_divergent_runtime_identity(self):
        def divergent(method, url, token, payload=None, timeout=120):
            if url.endswith("/runtime-state?environment=production"):
                return 200, {"ok": True, "projectSlug": "demo", "environment": "production",
                             "count": 1, "states": [{"deploymentId": "dep_" + "9" * 24,
                                                      "status": "running",
                                                      "environmentDigest": CURRENT_DIGEST}]}
            return self.fake_bearer(method, url, token, payload, timeout)
        with patch.object(self.module, "_bearer_json", side_effect=divergent), \
             patch.object(self.module, "_executor_runtime_client", return_value=("http://executor", "token")):
            with self.assertRaisesRegex(RuntimeError, "divergiu do runtime consultado"):
                self.module._rehydrate_historical_compose_runtime("demo", 15, self.row, self.detail)


    def test_prepare_compose_goes_directly_to_app_only_rehydration(self):
        new_dep = "dep_" + "8" * 24
        bridges = []
        with patch.object(self.module, "_multiservice_reactivate", side_effect=AssertionError("legacy reactivate")), \
             patch.object(self.module, "_rehydrate_historical_compose_runtime",
                          return_value={"deployment_id": new_dep}) as rehydrate, \
             patch.object(self.module, "_multiservice_bridge",
                          side_effect=lambda *args: bridges.append(args) or {"ok": True}), \
             patch.object(self.module, "_clients", return_value=("http://komodo", "", "")), \
             patch.object(self.module, "_post", return_value=(200, {"ok": True})), \
             patch.object(self.module, "_external_ok", return_value=True), \
             patch.object(self.module, "_rm"):
            result = self.module.historical_publication_prepare(
                "demo", 15, {"username": "alice", "groups": [], "admin": False})
        self.assertTrue(result["ok"])
        rehydrate.assert_called_once()
        self.assertEqual(bridges[0][1], new_dep)
        con = sqlite3.connect(self.db)
        con.row_factory = sqlite3.Row
        detail = json.loads(con.execute(
            "select detail_json from project_publications where project_slug='demo' and deploy_number=15").fetchone()[0])
        con.close()
        self.assertEqual(detail["productionDeploymentId"], new_dep)
        self.assertTrue(detail.get("applicationOnlyCurrentDatabase"))


if __name__ == "__main__":
    unittest.main()
