import importlib.util
import sys
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
LIB = ROOT / "components/control-plane/srv/cloudif/lib/cloudif_portal_publications.py"


class JobErrorMessageTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        sys.path.insert(0, str(LIB.parent))
        spec = importlib.util.spec_from_file_location("job_error_module", LIB)
        cls.module = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(cls.module)

    def test_stale_directory_is_actionable(self):
        text = self.module._job_error_message(PermissionError("release_directory_stale"))
        self.assertIn("desatualizado", text)
        self.assertNotEqual(text, "release_directory_stale")

    def test_missing_identity_explains_next_step(self):
        text = self.module._job_error_message(PermissionError("release_identity_not_found"))
        self.assertIn("diretório", text)
        self.assertIn("administrador", text)

    def test_unknown_error_is_preserved(self):
        self.assertEqual(self.module._job_error_message(RuntimeError("algum_defeito_novo")), "algum_defeito_novo")

    def test_failure_detail_keeps_raw_code(self):
        source = LIB.read_text()
        self.assertIn("'code':str(exc)[:200]", source)
        self.assertEqual(source.count("'code':str(exc)[:200]"), 2)


if __name__ == "__main__":
    unittest.main()
