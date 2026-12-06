from pathlib import Path
import sys
import unittest

LIB = Path(__file__).resolve().parents[2] / "components/control-plane/srv/cloudif/lib"
sys.path.insert(0, str(LIB))

import cloudif_mcp_groups as groups  # noqa: E402


class GroupNamingTests(unittest.TestCase):
    def test_existing_tenants_keep_their_groups(self):
        expected = {
            "akadmin": "CloudIFF-Akadmin-MCP",
            "iff1742962-agendaunica": "CloudIFF-AgendaUnica-MCP",
            "iff1742962-cadales": "CloudIFF-Cadales-MCP",
            "iff1742962-cpuhub": "CloudIFF-Cpuhub-MCP",
            "iff1742962-laboratoriodehardware": "CloudIFF-LaboratorioDeHardware-MCP",
            "iff1742962-paperclip": "CloudIFF-Paperclip-MCP",
            "iff1860746-silvipro": "CloudIFF-Silvipro-MCP",
            "iff3546365-msha": "CloudIFF-Msha-MCP",
        }
        for tenant, name in expected.items():
            self.assertEqual(groups.group_name(tenant), name)

    def test_unknown_tenant_falls_back_to_the_slug(self):
        self.assertEqual(groups.group_name("iff1742962-novo-projeto"), "CloudIFF-NovoProjeto-MCP")
        self.assertEqual(groups.group_name("teste"), "CloudIFF-Teste-MCP")

    def test_empty_tenant_is_skipped(self):
        self.assertEqual(groups.group_name(""), "")
        self.assertFalse(groups.ensure_project_group("")["ok"])


class ProtectionTests(unittest.TestCase):
    def test_admin_group_is_never_touched(self):
        for call in (
            groups.ensure_project_group("admin"),
            groups.release_project_group("admin", delete=True),
            groups.group_status("admin"),
        ):
            self.assertTrue(call["skipped"])
            self.assertEqual(call["reason"], "protected_group")
            self.assertEqual(call["group"], "CloudIFF-Admin-MCP")

    def test_generated_orm_code_compiles(self):
        for code in (
            groups._ensure_code("CloudIFF-Teste-MCP", "iff1", ""),
            groups._release_code("CloudIFF-Teste-MCP", True),
            groups._release_code("CloudIFF-Teste-MCP", False),
            groups._status_code("CloudIFF-Teste-MCP"),
        ):
            compile(code, "<orm>", "exec")
        self.assertIn("delete_group = True", groups._release_code("CloudIFF-Teste-MCP", True))
        self.assertIn("delete_group = False", groups._release_code("CloudIFF-Teste-MCP", False))


class FailureToleranceTests(unittest.TestCase):
    def setUp(self):
        self.original = groups._ak_shell

    def tearDown(self):
        groups._ak_shell = self.original

    def test_timeout_and_errors_do_not_raise(self):
        def boom(*_args, **_kwargs):
            raise RuntimeError("authentik_shell_failed")

        groups._ak_shell = boom
        for result in (
            groups.ensure_project_group("iff1742962-agendaunica", owner="iff1"),
            groups.release_project_group("iff1742962-agendaunica", delete=True),
            groups.group_status("iff1742962-agendaunica"),
        ):
            self.assertFalse(result["ok"])
            self.assertIn("warning", result)

    def test_dry_run_never_calls_authentik(self):
        def boom(*_args, **_kwargs):
            raise AssertionError("must not call authentik")

        groups._ak_shell = boom
        ensure = groups.ensure_project_group("iff1742962-agendaunica", owner="iff1", dry_run=True)
        release = groups.release_project_group("iff1742962-agendaunica", delete=True, dry_run=True)
        self.assertTrue(ensure["ok"] and ensure["dry_run"])
        self.assertTrue(release["ok"] and release["dry_run"])


if __name__ == "__main__":
    unittest.main()
