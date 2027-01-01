#!/usr/bin/env python3
"""Leituras determinísticas de slot + proveniência (os 3 bugs do ADR-001 v2).

Este módulo é a camada que o Portal deve usar NO LUGAR de:

  bug 1 — `select * from project_preview_source_links where project_slug=?` + `fetchone()`
          em cloudif_portal_publications.py:287, :916, :1168, :2492 e
          cloudif_project_environments_overview.py:81-87. Com duas linhas por projeto o
          `fetchone()` devolve uma linha arbitrária (ordem física), e o Portal passa a mostrar
          o commit/hostname de outra branch no cartão do W1.

  bug 2 — `_fixed_preview_generation()` (publications:125-131 e overview:129-136) usa
          `max(preview_generation) from publication_candidates`. Quando um candidato de H
          nascer de um slot de branch (W2), o `max()` sobe para 2 e o "canônico" passa a se
          chamar W2 — o número deixa de ser endereço e vira consequência do histórico de H.
          Aqui a resolução é `slot → linha` (`resolve_slot`), e o `max()` sobrevive só como
          shim depreciado (`fixed_preview_generation_compat`).

  bug 3 — W1 é artifact-linked (repo `-deploy`, commit do artefato publicado) e slot de branch
          é source-linked (espelho Forgejo, sha da branch). Misturar os dois faz o cabeçalho
          `X-CloudIFF-Source-Commit` prometer um commit que o runtime não serve.
          `provenance_errors()` é a regra única; `header_commit()` é a expectativa do header.

Nada aqui abre conexão de produção sozinho: todas as funções recebem `con`.
"""
from __future__ import annotations

import re
import sqlite3
import warnings
from typing import Any, Iterable

SLOTS_TABLE = "project_preview_slots"
SOURCE_LINK_TABLE = "project_preview_source_links"
HEADER = "X-CloudIFF-Source-Commit"

#: modos de proveniência aceitos (espelham o CHECK de migration.sql)
SOURCE_MODES = ("artifact-linked", "source-linked", "linked-compose", "multiservice")
#: um slot de branch é sempre source-linked; estes modos são "de infraestrutura" e só o canônico usa
CANONICAL_MODES = ("artifact-linked", "linked-compose", "multiservice")
#: repositório de deploy nunca é fonte de slot de branch (bug 3)
DEPLOY_REPO_SUFFIX = "-deploy"

_STAGE_RE = re.compile(r"^W([1-9][0-9]*)$")
_SHA_RE = re.compile(r"^[a-f0-9]{7,64}$")
_PUBLIC_NUMBER_RE = re.compile(r"^[1-9][0-9]{0,5}$")


class SlotReadError(Exception):
    """Erro de leitura/contrato de slot, com código estável para a API."""

    def __init__(self, code: str, message: str, status: int = 409):
        super().__init__(message)
        self.code = code
        self.message = message
        self.status = status


# ---------------------------------------------------------------------------
# Utilidades de esquema
# ---------------------------------------------------------------------------
def columns(con: sqlite3.Connection, table: str) -> list[str]:
    try:
        return [str(row[1]) for row in con.execute(f"pragma table_info({table})")]
    except sqlite3.Error:
        return []


def has_slot_column(con: sqlite3.Connection, table: str = SOURCE_LINK_TABLE) -> bool:
    return "slot" in columns(con, table)


def require_slot_column(con: sqlite3.Connection, table: str = SOURCE_LINK_TABLE) -> None:
    if not has_slot_column(con, table):
        raise SlotReadError(
            "slot_column_missing",
            f"{table}.slot não existe: aplique migration.sql antes de usar o modelo de slots "
            "(a leitura antiga sem filtro não é reativada como fallback).",
            status=503,
        )


def _row_to_dict(row: Any, cursor: sqlite3.Cursor) -> dict[str, Any] | None:
    if row is None:
        return None
    names = [d[0] for d in cursor.description or []]
    return {name: row[index] for index, name in enumerate(names)}


# ---------------------------------------------------------------------------
# Identidade W<n> (mesma gramática de `_stage_identity`, publications:821-825)
# ---------------------------------------------------------------------------
def stage_code(slot: int) -> str:
    return "W" + str(int(slot))


def slot_from_stage_code(code: str) -> int:
    match = _STAGE_RE.fullmatch(str(code or "").strip().upper())
    if not match:
        raise SlotReadError("preview_stage_code_invalid", f"stage_code inválido: {code!r}", 400)
    return int(match.group(1))


def stage_identity(public_number: int, slot: int) -> dict[str, Any]:
    """`{num}-w{n}-preview.cloudiff.duckdns.org` — nunca a branch no hostname (ADR §5.5)."""
    number = int(public_number)
    if not _PUBLIC_NUMBER_RE.fullmatch(str(number)):
        raise SlotReadError("preview_public_number_invalid", f"public_number inválido: {public_number!r}", 400)
    name = f"{number}-w{int(slot)}-preview"
    hostname = name + ".cloudiff.duckdns.org"
    return {
        "code": stage_code(slot),
        "name": name,
        "hostname": hostname,
        "url": "https://" + hostname + "/",
    }


# ---------------------------------------------------------------------------
# bug 1 — leituras sempre filtradas por slot
# ---------------------------------------------------------------------------
def canonical_slot(con: sqlite3.Connection, slug: str) -> int | None:
    """Número do slot canônico do projeto, ou None se a migração não backfillou o projeto."""
    row = con.execute(
        f"select slot from {SLOTS_TABLE} where project_slug=? and kind='canonical'",
        (slug,),
    ).fetchone()
    return int(row[0]) if row else None


def canonical_source_link(con: sqlite3.Connection, slug: str) -> dict[str, Any] | None:
    """Linha de `project_preview_source_links` do canônico, de forma determinística.

    Substitui `con.execute('select * from project_preview_source_links where project_slug=?',
    (slug,)).fetchone()`. Sempre há filtro por slot; quando o backfill não marcou o canônico,
    a escolha é `order by slot asc limit 1` — determinística, ao contrário do `fetchone()` solto.
    """
    require_slot_column(con)
    slot = canonical_slot(con, slug)
    cursor = con.execute(
        f"select * from {SOURCE_LINK_TABLE} where project_slug=? and slot=? limit 1",
        (slug, slot if slot is not None else 1),
    )
    row = _row_to_dict(cursor.fetchone(), cursor)
    if row is None and slot is not None:
        cursor = con.execute(
            f"select * from {SOURCE_LINK_TABLE} where project_slug=? order by slot asc limit 1",
            (slug,),
        )
        row = _row_to_dict(cursor.fetchone(), cursor)
    return row


def source_link_for_slot(con: sqlite3.Connection, slug: str, slot: int) -> dict[str, Any] | None:
    require_slot_column(con)
    cursor = con.execute(
        f"select * from {SOURCE_LINK_TABLE} where project_slug=? and slot=? limit 1",
        (slug, int(slot)),
    )
    return _row_to_dict(cursor.fetchone(), cursor)


def source_link_app_container(con: sqlite3.Connection, slug: str, slot: int = 1) -> dict[str, str]:
    """Os três campos usados em publications:287 (snapshot integral de H)."""
    row = source_link_for_slot(con, slug, slot) or {}
    return {
        "app_container": str(row.get("app_container") or ""),
        "source_checkout": str(row.get("source_checkout") or ""),
        "source_commit": str(row.get("source_commit") or "").strip().lower(),
    }


# ---------------------------------------------------------------------------
# bug 2 — a resolução é `slot → linha`; `max()` deixa de ser fonte de verdade
# ---------------------------------------------------------------------------
def resolve_slot(con: sqlite3.Connection, slug: str, slot: int | None = None) -> dict[str, Any]:
    """Identidade autoritativa do slot (substitui `_fixed_preview_generation`)."""
    if slot is None:
        slot = canonical_slot(con, slug)
        if slot is None:
            raise SlotReadError(
                "preview_slot_not_found",
                f"projeto {slug} não possui slot canônico registrado (rode migrate.py --apply)",
                status=404,
            )
    cursor = con.execute(
        f"select * from {SLOTS_TABLE} where project_slug=? and slot=? limit 1",
        (slug, int(slot)),
    )
    row = _row_to_dict(cursor.fetchone(), cursor)
    if row is None:
        raise SlotReadError(
            "preview_slot_not_found", f"slot W{int(slot)} não existe no projeto {slug}", status=404
        )
    row["slot"] = int(row["slot"])
    row["generation"] = row["slot"]  # compatibilidade com o nome antigo no payload do Portal
    row["kind"] = str(row.get("kind") or "")
    row["is_canonical"] = row["kind"] == "canonical"
    return row


def fixed_preview_generation_compat(con: sqlite3.Connection, slug: str) -> int:
    """Shim do antigo `_fixed_preview_generation`, agora DEPRECIADO.

    Devolve o número do slot canônico — nunca `max(preview_generation)`. O `max()` continua
    correto apenas para "próximo número acima do histórico" na alocação (`next_slot_number`).
    """
    warnings.warn(
        "_fixed_preview_generation foi substituída por resolve_slot(); "
        "o número do canônico não pode depender de publication_candidates.preview_generation",
        DeprecationWarning,
        stacklevel=2,
    )
    slot = canonical_slot(con, slug)
    return int(slot) if slot is not None else 1


def next_slot_number(con: sqlite3.Connection, slug: str) -> int:
    """Próximo inteiro acima do histórico (ADR §4.2): max(candidates.preview_generation, slots.slot) + 1."""
    candidate = con.execute(
        "select coalesce(max(preview_generation),0) from publication_candidates where project_slug=?",
        (slug,),
    ).fetchone()
    slot = con.execute(
        f"select coalesce(max(slot),0) from {SLOTS_TABLE} where project_slug=?",
        (slug,),
    ).fetchone()
    history = max(int(candidate[0] or 0) if candidate else 0, int(slot[0] or 0) if slot else 0)
    return history + 1


# ---------------------------------------------------------------------------
# bug 3 — proveniência: W1 artifact-linked, slot de branch source-linked
# ---------------------------------------------------------------------------
def expected_source_mode(kind: str) -> str:
    return "artifact-linked" if str(kind) == "canonical" else "source-linked"


def is_deploy_repo(repo: str) -> bool:
    return str(repo or "").strip().endswith(DEPLOY_REPO_SUFFIX)


def provenance_errors(row: dict[str, Any]) -> list[str]:
    """Lista de violações de proveniência (vazio = consistente).

    * slot de branch: `source_mode='source-linked'`, repositório de espelho (não `-deploy`);
    * canônico: `source_mode` de infraestrutura (`artifact-linked`/`linked-compose`/`multiservice`);
    * `artifact_image_id` só existe em artifact-linked, e artifact-linked exige o campo;
    * commit, quando presente, é hexadecimal de 7..64 caracteres.
    """
    problems: list[str] = []
    kind = str(row.get("kind") or "")
    mode = str(row.get("source_mode") or "")
    repo = str(row.get("source_repo") or "")
    commit = str(row.get("source_commit") or "").strip().lower()
    artifact = str(row.get("artifact_image_id") or "")

    if kind not in ("canonical", "branch"):
        problems.append(f"kind inválido: {kind!r}")
        return problems
    if mode not in SOURCE_MODES:
        problems.append(f"source_mode inválido: {mode!r}")

    if kind == "branch":
        if mode != "source-linked":
            problems.append(f"slot de branch exige source-linked, veio {mode!r}")
        if is_deploy_repo(repo):
            problems.append(f"slot de branch não pode ler o repositório de deploy ({repo})")
        if artifact:
            problems.append("slot de branch não possui artifact_image_id (é source-linked)")
    else:
        if mode not in CANONICAL_MODES:
            problems.append(f"canônico não pode ser {mode!r}")
        if mode == "artifact-linked" and not artifact:
            problems.append("canônico artifact-linked sem artifact_image_id")
        if mode != "artifact-linked" and artifact and not artifact.startswith(("sha256:", "compose-snapshot:", "multiservice:")):
            problems.append(f"artifact_image_id fora do formato esperado: {artifact}")

    if commit and not _SHA_RE.fullmatch(commit):
        problems.append(f"source_commit inválido: {commit!r}")
    return problems


def assert_provenance(row: dict[str, Any]) -> dict[str, Any]:
    problems = provenance_errors(row)
    if problems:
        raise SlotReadError(
            "preview_slot_source_mismatch",
            "proveniência do slot inconsistente: " + "; ".join(problems),
            status=409,
        )
    return row


def header_commit(row: dict[str, Any]) -> str:
    """Commit que o runtime DEVE devolver em `X-CloudIFF-Source-Commit` para este slot.

    Canônico artifact-linked serve o commit do artefato publicado; slot de branch serve o sha
    do espelho. Se os dois se confundirem, o header mente — é o bug 3 do ADR.
    """
    assert_provenance(row)
    commit = str(row.get("source_commit") or "").strip().lower()
    mode = str(row.get("source_mode") or "")
    if mode == "artifact-linked" and not commit:
        raise SlotReadError(
            "preview_slot_source_mismatch",
            "canônico artifact-linked sem commit de artefato; o header não pode ser provado",
            409,
        )
    return commit


def expected_source_repo(row: dict[str, Any]) -> str:
    """Repositório de onde o materializador deve construir: mirror (branch) ou deploy (canônico)."""
    kind = str(row.get("kind") or "")
    repo = str(row.get("source_repo") or "")
    if kind == "branch" and is_deploy_repo(repo):
        raise SlotReadError("preview_slot_source_mismatch", "slot de branch aponta para o repo de deploy", 409)
    return repo


# ---------------------------------------------------------------------------
# Scanner estático: encontra leituras sem filtro de slot (bug 1) em código Python
# ---------------------------------------------------------------------------
def sql_literals(source: str) -> Iterable[dict[str, Any]]:
    """Extrai literais de string do código Python com o número de linha de início.

    Usa `tokenize` (e não regex) porque o código do Portal tem strings de uma linha, strings
    triplas multilinha e aspas dentro de SQL — regex ingênua funde literais e some com sites.
    """
    import ast
    import io
    import tokenize

    try:
        stream = tokenize.generate_tokens(io.StringIO(source).readline)
    except (tokenize.TokenError, IndentationError):
        return
    while True:
        try:
            token = next(stream)
        except StopIteration:
            return
        except (tokenize.TokenError, IndentationError):
            return
        if token.type != tokenize.STRING:
            continue
        try:
            body = ast.literal_eval(token.string)
        except (ValueError, SyntaxError):
            continue
        if not isinstance(body, str) or SOURCE_LINK_TABLE not in body:
            continue
        yield {"line": token.start[0], "end_line": token.end[0],
               "col": token.start[1], "sql": body, "literal": token.string}


def is_slot_filtered(sql: str) -> bool:
    flat = " ".join(str(sql).split()).lower()
    if re.search(r"\bslot\s*=\s*(\?|[:$]|\d+)", flat):
        return True
    if "order by slot" in flat:
        return True
    if re.search(r"\bslot\s+in\s*\(", flat):
        return True
    return False


def unfiltered_source_link_reads(source: str) -> list[dict[str, Any]]:
    """Lista de leituras de `project_preview_source_links` sem filtro de slot."""
    lines = source.splitlines()
    offenders: list[dict[str, Any]] = []
    for literal in sql_literals(source):
        if is_slot_filtered(literal["sql"]):
            continue
        start = max(0, int(literal["line"]) - 1)
        end = min(len(lines), int(literal.get("end_line") or literal["line"]) + 2)
        window = "\n".join(lines[start:end])
        offenders.append({
            "line": literal["line"],
            "sql": " ".join(literal["sql"].split())[:200],
            "fetchone": "fetchone" in window,
        })
    return offenders


def scan_file(path: str | Any) -> list[dict[str, Any]]:
    with open(path, encoding="utf-8") as handle:
        return unfiltered_source_link_reads(handle.read())


if __name__ == "__main__":  # pragma: no cover - utilitário de linha de comando
    import json
    import sys

    if len(sys.argv) < 2:
        print("uso: python slot_reads.py <arquivo.py> [...]", file=sys.stderr)
        raise SystemExit(2)
    report = {path: scan_file(path) for path in sys.argv[1:]}
    print(json.dumps(report, ensure_ascii=False, indent=2))
    raise SystemExit(1 if any(report.values()) else 0)
