import ast
import importlib.util
import json
import sqlite3
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

from portal.core.publication_summary import clean_general_publication_body, individual_publication_body

ROOT = Path(__file__).resolve().parents[2]
MODULE_PATH = ROOT / "components/control-plane/srv/cloudif/lib/cloudif_ui_publications.py"
COMMIT = "a" * 40
DIGEST = "b" * 64


class PublicationDigestIdentityTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.db = Path(self.tmp.name) / "portal.db"
        with sqlite3.connect(self.db) as con:
            con.executescript("""
                create table production_releases(project_slug text, publication_number integer,
                    candidate_number integer, deploy_number integer, status text, hostname text,
                    stage_code text, is_active integer, artifact_image_id text);
                create table publication_candidates(project_slug text, candidate_number integer,
                    commit_sha text, runtime_diff_json text);
                create table project_publications(project_slug text, public_number integer,
                    deploy_number integer, version text, status text, commit_sha text,
                    version_hostname text, is_active integer, detail_json text);
                create table project_publication_aliases(project_slug text, alias text);
            """)
        spec = importlib.util.spec_from_file_location("publication_digest_ui", MODULE_PATH)
        self.ui = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(self.ui)
        self.ui.DB = str(self.db)

    def canonical(self, number=3, digest="sha256:" + DIGEST, metadata=None, active=1):
        with sqlite3.connect(self.db) as con:
            con.execute("insert into publication_candidates values(?,?,?,?)",
                        ("demo", number, COMMIT, json.dumps(metadata or {})))
            con.execute("insert into production_releases values(?,?,?,?,?,?,?,?,?)",
                        ("demo", number, number, number, "published", "demo.cloudiff.duckdns.org",
                         "P" + str(number), active, digest))

    def panel(self):
        with patch.object(self.ui, "_project_context", return_value={}),              patch.object(self.ui, "_project_information", return_value=""),              patch.object(self.ui, "_configuration_controls", return_value='<input name="slug" value="demo">'):
            return self.ui.publication_panel("demo")

    def card(self):
        return ('<article class="publication-project card"><h2>Demo</h2><code>demo</code>'
                + self.panel() + '</article>')

    def test_active_publication_keeps_complete_digest_and_commit(self):
        self.canonical()
        markup = self.panel()
        self.assertIn('class="publication-identity"', markup)
        self.assertIn("sha256:" + DIGEST, markup)
        self.assertIn(COMMIT, markup)
        self.assertIn("P3", markup)

    def test_individual_adaptation_preserves_identity(self):
        self.canonical()
        markup = individual_publication_body(self.card(), "demo")
        self.assertIn('class="publication-identity"', markup)
        self.assertIn("sha256:" + DIGEST, markup)
        self.assertIn(COMMIT, markup)

    def test_landing_adaptation_preserves_identity(self):
        self.canonical()
        markup = clean_general_publication_body(self.card())
        self.assertIn('class="publication-identity"', markup)
        self.assertIn("sha256:" + DIGEST, markup)
        self.assertIn(COMMIT, markup)

    def test_history_has_digest_for_each_publication(self):
        self.canonical()
        self.canonical(2, "sha256:" + "c" * 64, active=0)
        markup = self.panel()
        self.assertIn("<th>Artefato</th>", markup)
        self.assertIn("sha256:" + DIGEST, markup)
        self.assertIn("sha256:" + "c" * 64, markup)

    def test_snapshot_identity_uses_snapshot_digest(self):
        self.canonical(metadata={"composeSnapshotId": "snap_demo", "snapshotDigest": "d" * 64})
        markup = self.panel()
        self.assertIn("Snapshot SHA-256", markup)
        self.assertIn("sha256:" + "d" * 64, markup)
        self.assertIn("snap_demo", markup)

    def test_legacy_record_retains_recorded_digest(self):
        with sqlite3.connect(self.db) as con:
            con.execute("insert into project_publications values(?,?,?,?,?,?,?,?,?)",
                        ("demo", 1001, 1, "d1", "published", COMMIT,
                         "1001-d1.cloudiff.duckdns.org", 1,
                         json.dumps({"artifactImageId": "sha256:" + DIGEST})))
        self.assertIn("sha256:" + DIGEST, self.panel())

    def test_missing_digest_is_not_replaced_by_commit(self):
        self.canonical(digest="")
        markup = self.panel()
        self.assertIn("Digest não registrado", markup)
        self.assertNotIn("sha256:" + COMMIT, markup)

    def test_malformed_metadata_does_not_hide_valid_image_identity(self):
        self.canonical(metadata={"snapshotDigest": DIGEST})
        with sqlite3.connect(self.db) as con:
            con.execute("update publication_candidates set runtime_diff_json='not-json'")
        self.assertIn("sha256:" + DIGEST, self.panel())

    def test_snapshot_identifier_is_escaped(self):
        self.canonical(metadata={"composeSnapshotId": '<svg onload="bad">', "snapshotDigest": DIGEST})
        markup = self.panel()
        self.assertIn("&lt;svg", markup)
        self.assertNotIn("<svg", markup)

    def test_identity_helpers_match_between_deployment_copies(self):
        current = ROOT / "components/control-plane/current-apps/portal-current/cloudif_ui_publications.py"
        names = {"_artifact_identity", "_artifact_html", "_publication_identity"}
        def helpers(path):
            return {node.name: ast.dump(node) for node in ast.parse(path.read_text()).body
                    if isinstance(node, ast.FunctionDef) and node.name in names}
        self.assertEqual(set(helpers(MODULE_PATH)), names)
        self.assertEqual(helpers(MODULE_PATH), helpers(current))

    def test_invalid_digest_never_becomes_html_or_identity(self):
        self.canonical(digest='<svg onload="bad">')
        markup = self.panel()
        self.assertIn("Digest não registrado", markup)
        self.assertNotIn("<svg", markup)
        self.assertNotIn("&lt;svg", markup)


if __name__ == "__main__":
    unittest.main()
