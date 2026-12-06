import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
JS = ROOT / "portal/design/publication-release.js"


class QueueLabelTest(unittest.TestCase):
    def test_any_queued_job_shows_global_position(self):
        js = JS.read_text()
        self.assertIn("const queueLabel = job.status === 'queued' && position > 0", js)
        self.assertIn("release-job-queue", js)

    def test_queued_job_uses_indeterminate_progress(self):
        js = JS.read_text()
        self.assertIn("progressBar", js)
        self.assertIn("<progress aria-label=\"${esc(queueLabel)}\"></progress>", js)

    def test_running_job_keeps_percentage(self):
        js = JS.read_text()
        self.assertIn("jobProgressPercent(job)", js)
        self.assertIn("release-job-percent", js)

    def test_history_prepare_keeps_its_label(self):
        js = JS.read_text()
        self.assertIn("Preparando versão histórica", js)


if __name__ == "__main__":
    unittest.main()
