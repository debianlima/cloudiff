"""Member include/exclude hook for the project MCP group.

Covers the helper (CloudIFF-<Projeto>-MCP) and the portal ACL boundary that
calls it, using an in-memory stand-in for the Authentik ORM.
"""
from pathlib import Path
import contextlib
import io
import json
import re
import sqlite3
import sys
import tempfile
import unittest

ROOT = Path(__file__).resolve().parents[2]
LIB = ROOT / "components/control-plane/srv/cloudif/lib"
sys.path.insert(0, str(LIB))

import cloudif_mcp_groups as groups  # noqa: E402
import cloudif_project_acl_module as acl  # noqa: E402

TENANT = "iff1742962-agendaunica"
GROUP = "CloudIFF-AgendaUnica-MCP"
ADMIN = "CloudIFF-Admin-MCP"


class FakeAuthentik:
    """Minimal in-memory stand-in for the Authentik ORM used by the helper."""

    def __init__(self):
        self.groups = {}
        self.calls = []

    @staticmethod
    def _literal(code, var):
        match = re.search(r"^%s = (.+)$" % var, code, re.M)
        if not match:
            raise AssertionError("literal %s not found" % var)
        return json.loads(match.group(1))

    def __call__(self, code, marker, timeout=None):
        self.calls.append(code)
        name = self._literal(code, "name")

        if "get_or_create" in code:
            created = name not in self.groups
            members = self.groups.setdefault(name, set())
            owner = self._literal(code, "owner")
            if not owner:
                return {"ok": True, "group": name, "created": created,
                        "linked": False, "member": ""}
            linked = owner not in members
            members.add(owner)
            return {"ok": True, "group": name, "created": created,
                    "linked": linked, "member": owner}

        if "group.users.remove" in code:
            username = self._literal(code, "username")
            members = self.groups.get(name)
            if members is None:
                return {"ok": True, "group": name, "unlinked": False,
                        "member": username, "missing_group": True}
            removed = username in members
            members.discard(username)
            return {"ok": True, "group": name, "unlinked": removed,
                    "member": username}

        if "group.users.clear" in code:
            members = self.groups.pop(name, None)
            return {"ok": True, "group": name,
                    "removed_members": len(members or ()), "deleted": True}

        if "values_list" in code:
            members = self.groups.get(name)
            return {"ok": True, "group": name, "exists": members is not None,
                    "members": sorted(members or ())}

        raise AssertionError("unexpected ORM code")


class HelperUnlinkTests(unittest.TestCase):
    def setUp(self):
        self.fake = FakeAuthentik()
        self.original = groups._ak_shell
        groups._ak_shell = self.fake

    def tearDown(self):
        groups._ak_shell = self.original

    def test_include_creates_link(self):
        result = groups.ensure_project_group(TENANT, owner="iff1")
        self.assertTrue(result["ok"])
        self.assertTrue(result["linked"])
        self.assertEqual(self.fake.groups[GROUP], {"iff1"})

    def test_include_twice_does_not_duplicate(self):
        first = groups.ensure_project_group(TENANT, owner="iff1")
        second = groups.ensure_project_group(TENANT, owner="iff1")
        self.assertTrue(first["ok"] and second["ok"])
        self.assertTrue(first["linked"])
        self.assertFalse(second["linked"])
        self.assertEqual(self.fake.groups[GROUP], {"iff1"})

    def test_exclude_removes_only_that_user(self):
        groups.ensure_project_group(TENANT, owner="iff1")
        groups.ensure_project_group(TENANT, owner="iff2")
        result = groups.unlink_project_member(TENANT, "iff1")
        self.assertTrue(result["ok"])
        self.assertTrue(result["unlinked"])
        self.assertEqual(self.fake.groups[GROUP], {"iff2"})

    def test_exclude_twice_is_idempotent(self):
        groups.ensure_project_group(TENANT, owner="iff1")
        first = groups.unlink_project_member(TENANT, "iff1")
        second = groups.unlink_project_member(TENANT, "iff1")
        self.assertTrue(first["ok"] and second["ok"])
        self.assertTrue(first["unlinked"])
        self.assertFalse(second["unlinked"])
        self.assertEqual(self.fake.groups[GROUP], set())

    def test_exclude_never_touches_admin_group(self):
        self.fake.groups[ADMIN] = {"admin-only"}
        result = groups.unlink_project_member("admin", "iff1")
        self.assertTrue(result["skipped"])
        self.assertEqual(result["reason"], "protected_group")
        self.assertEqual(self.fake.groups[ADMIN], {"admin-only"})
        self.assertEqual(self.fake.calls, [])

    def test_exclude_with_empty_username_is_skipped(self):
        result = groups.unlink_project_member(TENANT, "  ")
        self.assertFalse(result["ok"])
        self.assertTrue(result["skipped"])
        self.assertEqual(self.fake.calls, [])

    def test_authentik_failure_returns_ok_false_without_exception(self):
        def boom(*_args, **_kwargs):
            raise RuntimeError("authentik_shell_failed")

        groups._ak_shell = boom
        for result in (
            groups.ensure_project_group(TENANT, owner="iff1"),
            groups.unlink_project_member(TENANT, "iff1"),
        ):
            self.assertFalse(result["ok"])
            self.assertIn("warning", result)

    def test_unlink_code_is_compilable_and_user_scoped(self):
        code = groups._unlink_code(GROUP, "iff1")
        compile(code, "<orm>", "exec")
        self.assertIn("group.users.remove(user)", code)
        self.assertIn('username = "iff1"', code)
        self.assertNotIn("users.clear", code)
        self.assertNotIn("delete()", code)
        self.assertNotIn(ADMIN, code)

    def test_dry_run_never_calls_authentik(self):
        result = groups.unlink_project_member(TENANT, "iff1", dry_run=True)
        self.assertTrue(result["ok"])
        self.assertTrue(result["dry_run"])
        self.assertEqual(self.fake.calls, [])


class AclHookTests(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.db = Path(self.tmp.name) / "portal.db"
        con = sqlite3.connect(self.db)
        con.executescript(
            """
            CREATE TABLE projects(slug TEXT PRIMARY KEY, name TEXT, tenant TEXT, owner TEXT);
            CREATE TABLE project_acl(
                id INTEGER PRIMARY KEY AUTOINCREMENT,
                slug TEXT,
                subject_type TEXT,
                subject TEXT,
                UNIQUE(slug, subject_type, subject)
            );
            """
        )
        con.execute(
            "INSERT INTO projects(slug,name,tenant,owner) VALUES('proj-a','A',?,'owner1')",
            (TENANT,),
        )
        con.execute(
            "INSERT INTO projects(slug,name,tenant,owner) VALUES('proj-admin','Admin','admin','owner2')"
        )
        con.execute(
            "INSERT INTO projects(slug,name,tenant,owner) VALUES('proj-no-tenant','X','','owner3')"
        )
        con.commit()
        con.close()

        self.fake = FakeAuthentik()
        self.original = (groups._ak_shell, acl.DB, acl.sync_komodo_acl)
        groups._ak_shell = self.fake
        acl.DB = str(self.db)
        acl.sync_komodo_acl = lambda slug: {"ok": True}

    def tearDown(self):
        groups._ak_shell, acl.DB, acl.sync_komodo_acl = self.original
        self.tmp.cleanup()

    def _acl_rows(self, slug):
        con = sqlite3.connect(self.db)
        try:
            return con.execute(
                "SELECT subject_type,subject FROM project_acl WHERE slug=? ORDER BY subject",
                (slug,),
            ).fetchall()
        finally:
            con.close()

    def test_add_member_links_project_group(self):
        acl.add_acl("proj-a", "iff1", "user")
        self.assertEqual(self.fake.groups[GROUP], {"iff1"})

    def test_add_member_uses_project_tenant_not_slug(self):
        acl.add_acl("proj-a", "iff1", "user")
        self.assertNotIn("CloudIFF-ProjA-MCP", self.fake.groups)

    def test_add_member_twice_converges_without_duplicating(self):
        acl.add_acl("proj-a", "iff1", "user")
        with self.assertRaises(RuntimeError):
            acl.add_acl("proj-a", "iff1", "user")
        self.assertEqual(self.fake.groups[GROUP], {"iff1"})
        self.assertEqual(self._acl_rows("proj-a"), [("user", "iff1")])

    def test_remove_member_unlinks_only_that_user(self):
        acl.add_acl("proj-a", "iff1", "user")
        acl.add_acl("proj-a", "iff2", "user")
        acl.remove_acl("proj-a", "iff1", "user")
        self.assertEqual(self.fake.groups[GROUP], {"iff2"})

    def test_remove_member_twice_is_safe(self):
        acl.add_acl("proj-a", "iff1", "user")
        acl.remove_acl("proj-a", "iff1", "user")
        acl.remove_acl("proj-a", "iff1", "user")
        self.assertEqual(self.fake.groups[GROUP], set())
        self.assertEqual(self._acl_rows("proj-a"), [])

    def test_remove_by_row_id_unlinks_member(self):
        acl.add_acl("proj-a", "iff1", "user")
        con = sqlite3.connect(self.db)
        rid = con.execute(
            "SELECT id FROM project_acl WHERE slug='proj-a' AND subject='iff1'"
        ).fetchone()[0]
        con.close()
        acl.remove_acl("proj-a", "", "", row_id=str(rid))
        self.assertEqual(self.fake.groups[GROUP], set())

    def test_group_principal_does_not_touch_mcp_group(self):
        acl.add_acl("proj-a", "CloudIF-Professores", "group")
        self.assertNotIn(GROUP, self.fake.groups)

    def test_tenantless_project_is_skipped(self):
        acl.add_acl("proj-no-tenant", "iff1", "user")
        self.assertEqual(self.fake.calls, [])

    def test_admin_tenant_cannot_be_modified(self):
        self.fake.groups[ADMIN] = {"admin-only"}
        acl.add_acl("proj-admin", "iff1", "user")
        acl.remove_acl("proj-admin", "iff1", "user")
        self.assertEqual(self.fake.groups[ADMIN], {"admin-only"})
        self.assertEqual(self._acl_rows("proj-admin"), [])

    def test_authentik_failure_does_not_fail_acl(self):
        def boom(*_args, **_kwargs):
            raise RuntimeError("authentik_shell_failed")

        groups._ak_shell = boom
        stderr = io.StringIO()
        with contextlib.redirect_stderr(stderr):
            acl.add_acl("proj-a", "iff1", "user")
        self.assertIn("MCP_GROUP_WARNING", stderr.getvalue())
        self.assertEqual(self._acl_rows("proj-a"), [("user", "iff1")])


if __name__ == "__main__":
    unittest.main()
