import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
JS = ROOT / "portal/design/publication-release.js"
LIB = ROOT / "components/control-plane/srv/cloudif/lib/cloudif_portal_publications.py"


class DigestIdentityTest(unittest.TestCase):
    def test_release_payload_exposes_environment_digest(self):
        source = LIB.read_text()
        self.assertIn("'environment_revision','created_by','created_at','published_at','environment_digest')", source)

    def test_history_row_renders_digest(self):
        js = JS.read_text()
        self.assertIn("Digest imutável do ambiente", js)
        self.assertIn("String(item.environment_digest).slice(0, 12)", js)

    def test_history_prepare_queue_progress_is_preserved(self):
        js = JS.read_text()
        self.assertIn("history_prepare", js)
        self.assertIn("Posição ${position} na fila global", js)

    def test_preview_branch_support_is_preserved(self):
        js = JS.read_text()
        self.assertIn("branchesLoaded", js)


if __name__ == "__main__":
    unittest.main()
