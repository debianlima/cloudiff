import unittest
from pathlib import Path
ROOT=Path(__file__).resolve().parents[2]
PUB=(ROOT/'components/control-plane/srv/cloudif/lib/cloudif_portal_publications.py').read_text()
UI=(ROOT/'components/control-plane/srv/cloudif/lib/cloudif_ui_publications.py').read_text()
JS=(ROOT/'portal/design/publication-release.js').read_text()
class PublicationArchiveReadModelTests(unittest.TestCase):
    def test_delete_archives_operational_history_but_preserves_audit_row(self):
        self.assertIn("set detail_json=?,status='archived',is_active=0",PUB)
        self.assertIn("set status='archived',is_active=0 where project_slug=? and publication_number=?",PUB)
        self.assertIn("'historyRemoved':True",PUB)
        self.assertIn("'canRehydrate':False",PUB)
    def test_release_flow_lists_only_operational_published_releases(self):
        # #102: release flow lista publicadas e arquivadas (arquivadas para historico/reidratacao).
        self.assertIn("production_releases where project_slug=? and status in ('published','archived')",PUB)
        self.assertIn("r.status in ('published','archived')",UI)
    def test_delete_action_reloads_dynamic_model(self):
        self.assertIn("await post(operation, payload);",JS)
        self.assertIn("await load();",JS)
        self.assertIn('data-release-action="production-history-prepare"',JS)
        self.assertIn('data-release-action="production-history-stop"',JS)
        self.assertIn("act('production/history/prepare'",JS)
        self.assertIn("act('production/history/stop'",JS)
        self.assertIn("status: 'succeeded'",JS)
        self.assertIn('deixará de aparecer nas listas',JS)
        self.assertIn("${deleteAllowed?`<button",JS)
        self.assertNotIn('Snapshot completo indisponível para reconstrução segura.',JS)
    def test_legacy_offline_release_can_be_deleted_finally(self):
        self.assertIn("'canDelete':(not online and not is_active)",PUB)
        self.assertIn("/komodo/publication/release/delete",PUB)
        self.assertIn("'runtimeDeleteMode']='legacy-final'",PUB)
        self.assertIn("'snapshotPreserved':snapshot_preserved",PUB)
        self.assertIn("data-delete-mode=\"${runtimeState.legacy?'legacy-final':'snapshot'}\"",JS)
        self.assertIn('não possui snapshot automático para reidratação',JS)
        self.assertIn('a auditoria técnica permanece interna',JS)

if __name__=='__main__':unittest.main()
