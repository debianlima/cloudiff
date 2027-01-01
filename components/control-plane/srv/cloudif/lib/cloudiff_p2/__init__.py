"""CloudIFF P2/P3 — pacote de versionamento/rollback, backup, métricas, capacity,
ACL/2FA/API keys, schedules e export/import ``.dokploy`` (implementação própria,
padrões Apache-2.0 do Dokploy com atribuição em NOTICE)."""
from __future__ import annotations

__version__ = "2.0.0"
__all__ = [
    "common", "schema", "versions", "backups", "metrics", "capacity",
    "acl", "schedules", "export_import", "cli",
]
