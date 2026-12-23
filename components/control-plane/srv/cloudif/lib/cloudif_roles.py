"""Vocabulário único de papéis e ranks do CloudIFF.

Fonte de verdade para os gates de leitura/escrita do Portal, do Preview e das
Integrações. Papéis legados são normalizados para o vocabulário canônico.
"""
from __future__ import annotations

from typing import Any

ROLE_RANK = {
    'viewer': 10,
    'member': 40,
    'developer': 60,
    'editor': 65,
    'maintainer': 80,
    'admin': 90,
    'administrator': 90,
    'owner': 100,
}

#: Sinônimos legados aceitos na normalização (não entram em ROLE_RANK).
ROLE_ALIASES = {
    'access': 'viewer',
    'read': 'viewer',
    'reader': 'viewer',
    'user': 'viewer',
    'write': 'editor',
    'manager': 'maintainer',
    'dono': 'owner',
    'proprietario': 'owner',
    'proprietário': 'owner',
}

READ_RANK = 10
WRITE_RANK = 60


def normalize_role(role: Any) -> str:
    """Devolve o papel canônico; '' quando ausente ou desconhecido."""
    value = str(role or '').strip().lower()
    value = ROLE_ALIASES.get(value, value)
    return value if value in ROLE_RANK else ''


def role_rank(role: Any) -> int:
    """Rank numérico do papel (0 para ausente/desconhecido)."""
    return ROLE_RANK.get(normalize_role(role), 0)


def can_read(role: Any) -> bool:
    return role_rank(role) >= READ_RANK


def can_write(role: Any) -> bool:
    return role_rank(role) >= WRITE_RANK
