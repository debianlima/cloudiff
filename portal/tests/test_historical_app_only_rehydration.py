from __future__ import annotations

import hashlib
import importlib.util
import json
import os
import sqlite3
import subprocess
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

ROOT = Path(__file__).resolve().parents[2]
EXECUTOR = ROOT / "components/runtime/current-apps/multiservice-deployment-executor-current/cloudif-multiservice-deployment-executor.py"
HIST_DEP = "dep_" + "1" * 24
CURRENT_DEP = "dep_" + "2" * 24
SNAPSHOT = "snap_" + "3" * 24
SNAPSHOT_DIGEST = "4" * 64
HIST_ENV_DIGEST = "5" * 64
CURRENT_ENV_DIGEST = "6" * 64
PLAN_DIGEST = "7" * 64
APP_ROOTFS_DIGEST = "8" * 64
DB_ROOTFS_DIGEST = "9" * 64


def load_executor(root: Path):
    keys = {
        "CLOUDIF_MULTISERVICE_DEPLOYMENT_EXECUTOR_TOKEN": "fixture-token",
        "CLOUDIF_MULTISERVICE_DEPLOYMENT_EXECUTOR_DB": str(root / "deployments.db"),
        "CLOUDIF_MULTISERVICE_DEPLOYMENT_RUN_DIR": str(root / "run"),
        "CLOUDIF_COMPOSE_SNAPSHOT_ROOT": str(root / "snapshots"),
        "CLOUDIF_COMPOSE_RUNTIME_ROOT": str(root / "runtime"),
    }
    previous = {key: os.environ.get(key) for key in keys}
    os.environ.update(keys)
    try:
        spec = importlib.util.spec_from_file_location("historical_app_only_executor", EXECUTOR)
        module = importlib.util.module_from_spec(spec)
        assert spec.loader
        spec.loader.exec_module(module)
    finally:
        for key, value in previous.items():
            if value is None:
                os.environ.pop(key, None)
            else:
                os.environ[key] = value
    module.init_db()
    return module


class HistoricalAppOnlyRehydrationTest(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        self.module = load_executor(self.root)
        self.current_network = self.module.network_name(CURRENT_DEP)
        self.new_network = self.module.network_name(HIST_DEP)
        self.current_app = self.module.container_name(CURRENT_DEP, "app")
        self.current_db = self.module.container_name(CURRENT_DEP, "db")
        self.new_app = self.module.container_name(HIST_DEP, "app")
        self.snapshot_root = self.module.COMPOSE_SNAPSHOT_ROOT / SNAPSHOT
        (self.snapshot_root / "artifacts/app").mkdir(parents=True)
        (self.snapshot_root / "artifacts/db").mkdir(parents=True)
        (self.snapshot_root / "artifacts/app/rootfs.tar.zst").write_bytes(b"app-rootfs")
        (self.snapshot_root / "artifacts/app/mount-0.tar").write_bytes(b"app-bind")
        (self.snapshot_root / "artifacts/db/rootfs.tar.zst").write_bytes(b"db-rootfs")
        (self.snapshot_root / "artifacts/db/mount-0.tar").write_bytes(b"db-volume")
        self.private = {
            "services": [
                {
                    "service": "app", "image_id": "sha256:" + "a" * 64,
                    "environment": ["DB_HOST=historical-db", "DB_PASS=historical-fixture"],
                    "entrypoint": [], "cmd": [], "user": "", "working_dir": "",
                    "healthcheck": {}, "cap_add": [], "cap_drop": [], "security_opt": [],
                    "read_only": False, "pids_limit": 0, "memory": 0, "nano_cpus": 0,
                    "shm_size": 0, "tmpfs": {}, "ports": [80], "requires_egress": True,
                    "mounts": [{"type": "bind", "archive": "artifacts/app/mount-0.tar",
                                "destination": "/var/www/html", "rw": True,
                                "source_name": "html"}], "overlays": [],
                    "rootfs": {"archive": "artifacts/app/rootfs.tar.zst", "sha256": APP_ROOTFS_DIGEST},
                },
                {
                    "service": "db", "image_id": "sha256:" + "b" * 64,
                    "environment": ["MYSQL_PASSWORD=historical-fixture"],
                    "entrypoint": [], "cmd": [], "user": "", "working_dir": "",
                    "healthcheck": {}, "cap_add": [], "cap_drop": [], "security_opt": [],
                    "read_only": False, "pids_limit": 0, "memory": 0, "nano_cpus": 0,
                    "shm_size": 0, "tmpfs": {}, "ports": [3306], "requires_egress": True,
                    "mounts": [{"type": "volume", "archive": "artifacts/db/mount-0.tar",
                                "destination": "/var/lib/mysql", "rw": True,
                                "source_name": "db-data"}], "overlays": [],
                    "rootfs": {"archive": "artifacts/db/rootfs.tar.zst", "sha256": DB_ROOTFS_DIGEST},
                },
            ]
        }
        private_path = self.snapshot_root / "private-spec.json"
        private_path.write_text(json.dumps(self.private))
        manifest = {
            "project_slug": "demo", "source_kind": "linked-compose", "source_digest": "c" * 64,
            "source_commit": "d" * 40, "edge_service": "app", "edge_port": 80,
            "services": [{"service": "app"}, {"service": "db"}],
            "private_spec_sha256": self.module._sha_file(private_path), "artifact_bytes": 1,
        }
        (self.snapshot_root / "manifest.json").write_text(json.dumps(manifest))
        con = self.module.db()
        con.execute("""insert into compose_snapshots(snapshot_id,project_slug,source_digest,snapshot_digest,
                    source_commit,edge_service,edge_port,manifest_json,status,created_at)
                    values(?,?,?,?,?,?,?,?,?,?)""",
                    (SNAPSHOT, "demo", "c" * 64, SNAPSHOT_DIGEST, "d" * 40,
                     "app", 80, json.dumps(manifest), "ready", 1))
        historical_services = [
            {"service": "app", "container_name": "old-app", "port": 80},
            {"service": "db", "container_name": "old-db", "port": 3306},
        ]
        current_services = [
            {"service": "app", "container_name": self.current_app, "port": 80},
            {"service": "db", "container_name": self.current_db, "port": 3306},
        ]
        for dep, snap, status, services, digest in (
            ("dep_" + "0" * 24, SNAPSHOT, "inactive", historical_services, HIST_ENV_DIGEST),
            (CURRENT_DEP, "snap_" + "e" * 24, "running", current_services, CURRENT_ENV_DIGEST),
        ):
            con.execute("""insert into deployments(deployment_id,project_slug,environment,build_job_id,
                        plan_digest,build_plan_digest,config_revision,config_digest,toolchain_digest,
                        archive_sha256,variables_digest,status,services_json,routes_json,error_json,
                        created_at,updated_at,snapshot_id) values(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)""",
                        (dep, "demo", "production", snap, PLAN_DIGEST,
                         SNAPSHOT_DIGEST if snap == SNAPSHOT else "f" * 64, 1, "1" * 64,
                         "2" * 64, "3" * 64, digest, status, json.dumps(services),
                         json.dumps([{"pathPrefix": "/", "service": "app", "stripPrefix": False}]),
                         "{}", 1, 1, snap))
        con.execute("""insert into runtime_states(project_slug,environment,deployment_id,status,
                    config_revision,config_digest,toolchain_digest,build_environment_digest,
                    runtime_environment_digest,environment_digest,build_job_id,variable_names_json,updated_at)
                    values(?,?,?,?,?,?,?,?,?,?,?,?,?)""",
                    ("demo", "production", CURRENT_DEP, "running", 1, "1" * 64, "2" * 64,
                     "", CURRENT_ENV_DIGEST, CURRENT_ENV_DIGEST, "snap_" + "e" * 24,
                     json.dumps({"app": ["DB_HOST", "DB_PASS"], "db": []}), 1))
        con.commit()
        con.close()
        self.payload = {
            "deployment_id": HIST_DEP, "project_slug": "demo", "snapshot_id": SNAPSHOT,
            "snapshot_digest": SNAPSHOT_DIGEST, "historical_environment_digest": HIST_ENV_DIGEST,
            "current_deployment_id": CURRENT_DEP, "current_environment_digest": CURRENT_ENV_DIGEST,
            "restore_mode": "application_only_current_database", "application_service": "app",
            "current_database_service": "db", "trace_id": "fixture-app-only",
        }
        self.calls = []
        self.captured_env = {}

    def current_inspect(self, name):
        if name == self.current_app:
            return [{"Id": "current-app-id", "State": {"Running": True, "Status": "running"},
                     "Config": {"Env": ["DB_HOST=db", "DB_PASS=current-fixture", "DB_NAME=current-db", "DB_USER=current-user",
                                         "CLOUDIF_DEPLOYMENT_ID=" + CURRENT_DEP]},
                     "NetworkSettings": {"Networks": {self.current_network: {"Aliases": ["app"]}}}}]
        if name == self.current_db:
            return [{"Id": "current-db-id", "State": {"Running": True, "Status": "running",
                                                        "Health": {"Status": "healthy"}},
                     "Config": {"Env": []},
                     "NetworkSettings": {"Networks": {self.current_network: {"Aliases": ["db"]}}}}]
        if name == self.new_app:
            return [{"Id": "new-app-id", "State": {"Running": True, "Status": "running"},
                     "Config": {"Env": []}, "NetworkSettings": {"Networks": {self.new_network: {}}}}]
        return []

    def fake_docker(self, *args, timeout=90, check=True):
        self.calls.append(args)
        if args[:2] == ("inspect", "-f"):
            name = args[-1]
            state = "running" if name in {self.new_app, self.current_app, self.current_db} else "exited"
            return subprocess.CompletedProcess(args, 0, state, "")
        if args[:1] == ("inspect",):
            rows = self.current_inspect(args[1])
            return subprocess.CompletedProcess(args, 0 if rows else 1, json.dumps(rows), "")
        if args[:3] == ("network", "inspect", "-f"):
            return subprocess.CompletedProcess(args, 1, "", "not found")
        if args[:2] == ("create", "--name"):
            return subprocess.CompletedProcess(args, 0, "new-app-id\n", "")
        if args[:1] == ("start",):
            return subprocess.CompletedProcess(args, 0, args[1] + "\n", "")
        if args[:2] in (("network", "create"), ("network", "connect"), ("network", "disconnect"),
                        ("network", "rm"), ("rm", "-f"), ("stop", self.new_app)):
            return subprocess.CompletedProcess(args, 0, "", "")
        if args[:3] == ("ps", "-a", "--format"):
            return subprocess.CompletedProcess(args, 0, self.current_app + "\n" + self.current_db + "\n" + self.new_app + "\n", "")
        if args[:2] == ("volume", "ls"):
            return subprocess.CompletedProcess(args, 0, "", "")
        return subprocess.CompletedProcess(args, 0, "", "")

    def fake_env_file(self, deployment_id, service, values):
        self.captured_env.update(values)
        path = self.root / "run" / "fixture.env"
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text("fixture")
        return path

    def fake_extract(self, archive, target):
        (target / "html").mkdir(parents=True, exist_ok=True)

    def call(self, payload=None):
        with patch.object(self.module, "docker", side_effect=self.fake_docker), \
             patch.object(self.module, "_snapshot_rootfs_image",
                          return_value=("sha256:" + "f" * 64, "snapshot-app:fixture")), \
             patch.object(self.module, "_extract_tar", side_effect=self.fake_extract), \
             patch.object(self.module, "_compose_container_ready", return_value=(True, "running")), \
             patch.object(self.module, "env_file", side_effect=self.fake_env_file), \
             patch.object(self.module, "_deployment_container_identity_digest", return_value="a" * 64):
            return self.module.rehydrate_historical_application(payload or self.payload)

    def test_app_only_restores_one_app_and_reuses_current_database(self):
        result = self.call()
        self.assertTrue(result["ok"])
        self.assertTrue(result["applicationOnly"])
        self.assertTrue(result["currentDatabaseReused"])
        self.assertFalse(result["historicalDatabaseRestored"])
        self.assertEqual(result["services"], 1)
        self.assertEqual(result["volumesCreated"], 0)
        create_calls = [call for call in self.calls if call and call[0] == "create"]
        self.assertEqual(len(create_calls), 1)
        self.assertIn(self.new_app, create_calls[0])
        self.assertNotIn(self.module.container_name(HIST_DEP, "db"), " ".join(create_calls[0]))
        self.assertFalse(any(call[:2] == ("volume", "create") for call in self.calls))
        self.assertIn(("network", "connect", "--alias", "db", self.new_network, self.current_db), self.calls)
        self.assertEqual(self.captured_env["DB_PASS"], "current-fixture")
        self.assertEqual(self.captured_env["DB_HOST"], "db")
        self.assertEqual(self.captured_env["CLOUDIF_DEPLOYMENT_ID"], HIST_DEP)
        self.assertNotIn("historical-fixture", json.dumps(result))
        con = self.module.db()
        row = con.execute("select environment,status,services_json from deployments where deployment_id=?", (HIST_DEP,)).fetchone()
        con.close()
        services = json.loads(row["services_json"])
        self.assertEqual(row["environment"], "production")
        self.assertEqual(row["status"], "running")
        self.assertEqual([item["service"] for item in services], ["app"])
        self.assertEqual(services[0]["external_dependency_containers"], [self.current_db])
        self.assertNotIn("dependency_containers", services[0])

    def test_restore_mode_and_current_binding_are_required(self):
        for key, value, code in (
            ("restore_mode", "full_snapshot", "invalid_restore_mode"),
            ("current_deployment_id", "dep_" + "a" * 24, "current_production_mismatch"),
            ("current_environment_digest", "b" * 64, "current_environment_digest_mismatch"),
            ("current_database_service", "cache", "current_database_service_missing"),
        ):
            payload = dict(self.payload)
            payload[key] = value
            with self.subTest(key=key), self.assertRaises(self.module.DeploymentError) as ctx:
                self.call(payload)
            self.assertEqual(ctx.exception.code, code)
            self.assertFalse(any(call and call[0] == "create" for call in self.calls))
            self.calls.clear()

    def test_current_database_must_be_running_healthy_and_alias_db(self):
        original = self.current_inspect
        for mutation, code in (("stopped", "current_database_not_running"),
                               ("unhealthy", "current_database_unhealthy"),
                               ("alias", "current_database_alias_missing")):
            def mutated(name, mutation=mutation):
                rows = original(name)
                if name == self.current_db and rows:
                    if mutation == "stopped": rows[0]["State"]["Running"] = False
                    if mutation == "unhealthy": rows[0]["State"]["Health"]["Status"] = "unhealthy"
                    if mutation == "alias": rows[0]["NetworkSettings"]["Networks"][self.current_network]["Aliases"] = []
                return rows
            with self.subTest(mutation=mutation), patch.object(self, "current_inspect", side_effect=mutated):
                with self.assertRaises(self.module.DeploymentError) as ctx:
                    self.call()
                self.assertEqual(ctx.exception.code, code)
            self.calls.clear()

    def test_application_service_cannot_restore_volume(self):
        self.private["services"][0]["mounts"][0]["type"] = "volume"
        (self.snapshot_root / "private-spec.json").write_text(json.dumps(self.private))
        manifest = json.loads((self.snapshot_root / "manifest.json").read_text())
        manifest["private_spec_sha256"] = self.module._sha_file(self.snapshot_root / "private-spec.json")
        (self.snapshot_root / "manifest.json").write_text(json.dumps(manifest))
        with self.assertRaises(self.module.DeploymentError) as ctx:
            self.call()
        self.assertEqual(ctx.exception.code, "application_only_volume_forbidden")
        self.assertFalse(any(call and call[0] == "create" for call in self.calls))

    def test_current_application_environment_is_required_and_not_exposed(self):
        original = self.current_inspect
        def missing_env(name):
            rows = original(name)
            if name == self.current_app and rows:
                rows[0]["Config"]["Env"] = ["DB_HOST=db"]
            return rows
        with patch.object(self, "current_inspect", side_effect=missing_env):
            with self.assertRaises(self.module.DeploymentError) as ctx:
                self.call()
        self.assertEqual(ctx.exception.code, "current_application_environment_incomplete")

    def test_deactivate_and_reactivate_never_control_current_database(self):
        self.call()
        self.calls.clear()
        with patch.object(self.module, "docker", side_effect=self.fake_docker):
            stopped = self.module.deactivate_deployment({"project_slug": "demo", "deployment_id": HIST_DEP,
                                                         "reason": "fixture stop"})
        self.assertEqual(stopped["servicesStopped"], [self.new_app])
        self.assertFalse(any(call[:1] == ("stop",) and self.current_db in call for call in self.calls))
        self.calls.clear()
        with patch.object(self.module, "docker", side_effect=self.fake_docker):
            started = self.module.reactivate_deployment({"project_slug": "demo", "deployment_id": HIST_DEP,
                                                         "environment_digest": CURRENT_ENV_DIGEST})
        self.assertEqual(started["servicesStarted"], [self.new_app])
        self.assertFalse(any(call[:1] == ("start",) and self.current_db in call for call in self.calls))

    def test_remove_detaches_current_database_without_stopping_or_removing_it(self):
        self.call()
        self.calls.clear()
        with patch.object(self.module, "docker", side_effect=self.fake_docker):
            result = self.module.remove_deployment(HIST_DEP)
        self.assertTrue(result["removed"])
        self.assertIn(("network", "disconnect", "-f", self.new_network, self.current_db), self.calls)
        self.assertFalse(any(call[:2] == ("rm", "-f") and self.current_db in call for call in self.calls))
        self.assertFalse(any(call[:1] == ("stop",) and self.current_db in call for call in self.calls))

    def test_inactive_same_snapshot_is_recreated_instead_of_conflicting(self):
        first = self.call()
        self.assertTrue(first["ok"])
        with patch.object(self.module, "docker", side_effect=self.fake_docker):
            self.module.deactivate_deployment({"project_slug": "demo", "deployment_id": HIST_DEP,
                                               "reason": "fixture inactive"})
        self.calls.clear()
        con = sqlite3.connect(self.module.DB_PATH); con.row_factory = sqlite3.Row
        digest = con.execute('select variables_digest from deployments where deployment_id=?', (HIST_DEP,)).fetchone()[0]
        con.close()
        retry = dict(self.payload)
        retry['historical_environment_digest'] = digest
        second = self.call(retry)
        self.assertTrue(second["ok"])
        self.assertFalse(second.get("idempotent", False))
        self.assertEqual(second["services"], 1)
        self.assertFalse(any(call[:2] == ("volume", "create") for call in self.calls))

    def test_running_different_snapshot_remains_conflict(self):
        self.call()
        other = "snap_" + "f" * 24
        with sqlite3.connect(self.module.DB_PATH) as con:
            con.execute("update deployments set snapshot_id=? where deployment_id=?", (other, HIST_DEP))
        with self.assertRaises(self.module.DeploymentError) as ctx:
            self.call()
        self.assertEqual(ctx.exception.code, "deployment_id_conflict")

    def test_route_is_explicit_and_legacy_endpoint_remains(self):
        source = EXECUTOR.read_text()
        self.assertIn("'/v1/compose-snapshots/rehydrate-application-current-database'", source)
        self.assertIn("'/v1/compose-snapshots/rehydrate-historical'", source)
        self.assertIn("def rehydrate_historical_application(payload:Any)->dict:", source)


if __name__ == "__main__":
    unittest.main()
