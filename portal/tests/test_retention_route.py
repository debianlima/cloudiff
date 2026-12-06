import importlib.util
import sys
import tempfile
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
MODULE_PATH = ROOT / "components/control-plane/srv/cloudif/lib/cloudif_portal_publications.py"
DISPATCHER = ROOT / "components/control-plane/srv/cloudif/lib/cloudif_portal_v2_coexist.py"


class RetentionRouteTest(unittest.TestCase):
    def setUp(self):
        sys.path.insert(0, str(MODULE_PATH.parent))
        spec = importlib.util.spec_from_file_location("retention_route_module", MODULE_PATH)
        self.module = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(self.module)
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.module.DB = Path(self.tmp.name) / "portal.db"

    def test_route_and_gate_exist_in_dispatcher(self):
        source = DISPATCHER.read_text()
        self.assertIn("/retention-plan'", source)
        self.assertIn("retention_plan_for_user", source)
        self.assertIn("retention_plan_unavailable", source)

    def test_permission_denied_for_unknown_project(self):
        self.module._project_allowed = lambda con, slug, user: None
        with self.assertRaises(PermissionError):
            self.module.retention_plan_for_user("demo", {"username": "x", "groups": []})

    def test_protected_reason_labels_are_human_readable(self):
        labels = getattr(self.module, "RETENTION_REASON_LABELS", {})
        self.assertEqual(labels.get("active"), "versão ativa no endereço principal")
        self.assertEqual(labels.get("previous"), "versão anterior imediata, mantida para rollback")
        self.assertEqual(labels.get("within_window"), "dentro da janela de retenção")

    def test_authorized_call_returns_plan(self):
        self.module._project_allowed = lambda con, slug, user: {"slug": slug}
        self.module.retention_plan = lambda slug: {"ok": True, "dryRun": True, "slug": slug}
        body = self.module.retention_plan_for_user("demo", {"username": "x", "groups": []})
        self.assertTrue(body["ok"])
        self.assertEqual(body["slug"], "demo")


if __name__ == "__main__":
    unittest.main()
