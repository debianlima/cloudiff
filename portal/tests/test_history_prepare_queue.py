import importlib.util
import sqlite3
import tempfile
import threading
import unittest
from pathlib import Path
from unittest.mock import Mock, patch

ROOT = Path(__file__).resolve().parents[2]
MODULE_PATH = ROOT / "components/control-plane/srv/cloudif/lib/cloudif_portal_publications.py"
COEXIST_PATH = ROOT / "components/control-plane/srv/cloudif/lib/cloudif_portal_v2_coexist.py"
RELEASE_JS_PATH = ROOT / "portal/design/publication-release.js"


class HistoryPrepareQueueTest(unittest.TestCase):
    def setUp(self):
        spec = importlib.util.spec_from_file_location("history_prepare_queue", MODULE_PATH)
        self.module = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(self.module)
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.db = Path(self.tmp.name) / "portal.db"
        self.module.DB = str(self.db)
        with sqlite3.connect(self.db) as con:
            con.executescript("""
                create table projects(slug text primary key, owner text, created_by text, tenant text);
                create table project_acl(slug text, subject_type text, subject text);
                insert into projects values('demo','alice','alice','');
                insert into projects values('other','bob','bob','');
            """)
            self.module._ensure_schema(con)
            for slug, public in (("demo", 1999), ("other", 1998)):
                con.execute("insert into project_public_ids values(?,?,'now','now')", (slug, public))
            for slug, number, public in (("demo", 2, 1999), ("demo", 1, 1999), ("other", 5, 1998)):
                active = 1 if number == 2 else 0
                con.execute(
                    """insert into production_releases(project_slug,public_number,publication_number,
                       candidate_number,deploy_number,stage_code,hostname,stable_hostname,
                       artifact_image_id,status,is_active,created_by,created_at)
                       values(?,?,?,?,?,?,?,?,?,'published',?,?,?)""",
                    (slug, public, number, number, number, "P" + str(number),
                     f"1999-p{number}-publication.cloudiff.duckdns.org",
                     "1999.cloudiff.duckdns.org", "sha256:" + str(number) * 64, active, "u", "now"))
        self.alice = {"username": "alice", "groups": [], "admin": False}
        self.bob = {"username": "bob", "groups": [], "admin": False}
        self.mallory = {"username": "mallory", "groups": [], "admin": False}
        self.admin = {"username": "root", "groups": ["CloudIF-Tenants-Admin"], "admin": True}

    def jobs(self):
        with sqlite3.connect(self.db) as con:
            con.row_factory = sqlite3.Row
            return [dict(x) for x in con.execute("select * from publication_jobs order by id").fetchall()]

    def test_enqueue_creates_global_fifo_job_with_position(self):
        first = self.module.enqueue_history_prepare("demo", 1, self.alice)
        self.assertTrue(first["ok"])
        self.assertFalse(first["alreadyQueued"])
        self.assertEqual(first["queuePosition"], 1)
        second = self.module.enqueue_history_prepare("other", 5, self.bob)
        self.assertEqual(second["queuePosition"], 2)
        rows = self.jobs()
        self.assertEqual([r["operation"] for r in rows], ["history_prepare", "history_prepare"])
        self.assertEqual([r["status"] for r in rows], ["queued", "queued"])
        self.assertEqual([r["publication_number"] for r in rows], [1, 5])

    def test_concurrent_enqueue_creates_one_job(self):
        barrier = threading.Barrier(2)
        results = []
        errors = []
        def enqueue():
            try:
                barrier.wait()
                results.append(self.module.enqueue_history_prepare("demo", 1, self.alice))
            except Exception as exc:
                errors.append(exc)
        workers = [threading.Thread(target=enqueue) for _ in range(2)]
        for worker in workers: worker.start()
        for worker in workers: worker.join()
        self.assertEqual(errors, [])
        self.assertEqual(len(self.jobs()), 1)
        self.assertEqual({item["jobId"] for item in results}, {self.jobs()[0]["id"]})
        self.assertEqual(sorted(item["alreadyQueued"] for item in results), [False, True])

    def test_enqueue_is_idempotent_while_pending(self):
        first = self.module.enqueue_history_prepare("demo", 1, self.alice)
        repeat = self.module.enqueue_history_prepare("demo", 1, self.alice)
        self.assertTrue(repeat["ok"])
        self.assertTrue(repeat["alreadyQueued"])
        self.assertEqual(repeat["jobId"], first["jobId"])
        self.assertEqual(len(self.jobs()), 1)

    def test_enqueue_denies_non_owner(self):
        with self.assertRaisesRegex(PermissionError, "responsável"):
            self.module.enqueue_history_prepare("demo", 1, self.mallory)
        self.assertEqual(self.jobs(), [])
        allowed = self.module.enqueue_history_prepare("demo", 1, self.admin)
        self.assertTrue(allowed["ok"])

    def test_enqueue_rejects_unknown_and_active_publication(self):
        with self.assertRaisesRegex(ValueError, "não encontrada"):
            self.module.enqueue_history_prepare("demo", 99, self.alice)
        with self.assertRaisesRegex(ValueError, "já está ativa"):
            self.module.enqueue_history_prepare("demo", 2, self.alice)
        self.assertEqual(self.jobs(), [])

    def test_latest_job_reports_queue_position(self):
        self.module.enqueue_history_prepare("demo", 1, self.alice)
        self.module.enqueue_history_prepare("other", 5, self.bob)
        demo = self.module.latest_job("demo")
        other = self.module.latest_job("other")
        self.assertEqual(demo["status"], "queued")
        self.assertEqual(demo["queuePosition"], 1)
        self.assertEqual(other["queuePosition"], 2)

    def test_run_job_prepares_with_revalidation(self):
        self.module.enqueue_history_prepare("demo", 1, self.alice)
        prepared = []
        def fake_prepare(slug, publication_number, user, progress=None):
            prepared.append((slug, publication_number, user["username"]))
            progress("rehydrate", "Reidratando snapshot aprovado.")
            return {"ok": True, "publicationNumber": publication_number, "stageCode": "P1",
                    "url": "https://1999-p1-publication.cloudiff.duckdns.org/"}
        with patch.object(self.module, "historical_publication_prepare", side_effect=fake_prepare):
            job = self.module.claim_next_job()
            self.assertEqual(job["operation"], "history_prepare")
            result = self.module.run_job(job)
        self.assertEqual(prepared, [("demo", 1, "alice")])
        self.assertTrue(result["ok"])
        row = self.jobs()[0]
        self.assertEqual(row["status"], "succeeded")
        self.assertIn("P1", row["message"])
        detail = __import__("json").loads(row["detail_json"])
        self.assertEqual(detail["stageCode"], "P1")

    def test_run_job_revoked_owner_fails_without_call(self):
        self.module.enqueue_history_prepare("demo", 1, self.alice)
        with sqlite3.connect(self.db) as con:
            con.execute("update projects set owner='carol' where slug='demo'")
        with patch.object(self.module, "historical_publication_prepare") as prepare:
            job = self.module.claim_next_job()
            self.assertIsNone(self.module.run_job(job))
            prepare.assert_not_called()
        self.assertEqual(self.jobs()[0]["status"], "failed")

    def test_run_job_rejects_tampered_binding(self):
        self.module.enqueue_history_prepare("demo", 1, self.alice)
        with sqlite3.connect(self.db) as con:
            con.execute("update publication_jobs set publication_number=2 where operation='history_prepare'")
        with patch.object(self.module, "historical_publication_prepare") as prepare:
            job = self.module.claim_next_job()
            self.assertIsNone(self.module.run_job(job))
            prepare.assert_not_called()
        self.assertEqual(self.jobs()[0]["status"], "failed")

    def test_progress_revalidates_job_before_every_stage(self):
        self.module.enqueue_history_prepare("demo", 1, self.alice)
        calls = []
        def cancel_during_prepare(slug, publication_number, user, progress=None):
            progress("preparing", "Primeira etapa")
            with sqlite3.connect(self.db) as con:
                con.execute("update publication_jobs set status='cancelled' where operation='history_prepare'")
            progress("routing", "Esta etapa não pode avançar")
            calls.append(True)
            return {"ok": True}
        with patch.object(self.module, "historical_publication_prepare", side_effect=cancel_during_prepare):
            job = self.module.claim_next_job()
            self.assertIsNone(self.module.run_job(job))
        self.assertEqual(calls, [])
        self.assertEqual(self.jobs()[0]["status"], "cancelled")

    def test_stop_refuses_to_race_running_prepare(self):
        self.module.enqueue_history_prepare("demo", 1, self.alice)
        self.module.claim_next_job()
        with self.assertRaisesRegex(RuntimeError, "preparo está em andamento"):
            self.module.historical_publication_stop("demo", 1, self.alice)
        self.assertEqual(self.jobs()[0]["status"], "running")

    def test_run_job_failure_marks_job_failed(self):
        self.module.enqueue_history_prepare("demo", 1, self.alice)
        with patch.object(self.module, "historical_publication_prepare",
                          side_effect=RuntimeError("reidratação falhou")):
            job = self.module.claim_next_job()
            self.assertIsNone(self.module.run_job(job))
        row = self.jobs()[0]
        self.assertEqual(row["status"], "failed")
        self.assertIn("reidratação falhou", row["message"])

    def test_stop_cancels_queued_prepare_once(self):
        self.module.enqueue_history_prepare("demo", 1, self.alice)
        with patch.object(self.module, "_clients", return_value=("http://fixture.invalid", "", "")), \
             patch.object(self.module, "_publisher_delete_stage", return_value={"ok": True}), \
             patch.object(self.module, "_legacy_publication_deactivate"), \
             patch.object(self.module, "_rm", Mock()):
            first = self.module.historical_publication_stop("demo", 1, self.alice)
            second = self.module.historical_publication_stop("demo", 1, self.alice)
        self.assertTrue(first["ok"])
        self.assertTrue(first["cancelledQueuedJob"])
        self.assertTrue(second["ok"])
        self.assertFalse(second["cancelledQueuedJob"])
        self.assertEqual(self.jobs()[0]["status"], "cancelled")

    def test_release_flow_job_reports_queue_position(self):
        self.module.enqueue_history_prepare("demo", 1, self.alice)
        with patch.object(self.module, "preview_status", return_value={"configured": False}), \
             patch.object(self.module, "_historical_release_runtime_state",
                          return_value={"state": "offline", "online": False, "healthy": False}):
            flow = self.module.release_flow_status("demo", self.alice)
        self.assertTrue(flow["ok"])
        self.assertEqual(flow["job"]["status"], "queued")
        self.assertEqual(flow["job"]["queuePosition"], 1)

    def test_coexist_prepare_operation_enqueues_instead_of_blocking(self):
        source = COEXIST_PATH.read_text(encoding="utf-8")
        self.assertIn("operation=='production/history/prepare':result=publications.enqueue_history_prepare(", source)
        self.assertNotIn("operation=='production/history/prepare':result=publications.historical_publication_prepare(", source)

    def test_queue_position_is_visible_and_indeterminate(self):
        source = RELEASE_JS_PATH.read_text(encoding="utf-8")
        self.assertIn("history_prepare: 'Preparando versão histórica'", source)
        self.assertIn("Posição ${position} na fila global", source)
        self.assertIn('role="status" aria-live="polite"', source)
        self.assertIn('<progress aria-label="${esc(queueStatus)}"></progress>', source)
        history_branch = source[source.index("if (job.operation === 'history_prepare')"):source.index("const percent = jobProgressPercent(job);")]
        self.assertNotIn('value=', history_branch)
        self.assertNotIn('%', history_branch)

    def test_deployment_copies_expose_same_history_queue(self):
        app_path = ROOT / "components/control-plane/current-apps/portal-current/cloudif_portal_publications.py"
        self.assertEqual(MODULE_PATH.read_bytes(), app_path.read_bytes())


if __name__ == "__main__":
    unittest.main()
