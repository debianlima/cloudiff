#!/usr/bin/env python3
"""cloudif_health_cache — read model de saúde da aba Health do Portal CloudIFF.

Problema que este módulo resolve
--------------------------------
`GET /api/repair-dashboard` (legado, em `cloudif-admin-portal-base.py`) faz
**uma chamada TCP ao Komodo agent por projeto, em série, com timeout de 35 s
cada e sem cache**, e ainda executa `UPDATE project_integrations` dentro do GET.
Pior caso medido por aritmética de timeout: 12 projetos x 35 s = 420 s por
requisição; o cliente re-poll a cada 15 s e as rodadas se empilham. Ver
`relatorios/pg-admin-health.md` §3.1, §3.2, §3.3 (QW-1, QW-2, QW-3, QW-7).

O que este módulo faz
--------------------
1. **GET nunca paga o fan-out.** A rota passa a ler um *snapshot* imutável em
   memória (swap de referência sob o GIL: microssegundos, sem lock no leitor).
2. **Refresher em background** (thread daemon, single-flight) mantém o snapshot
   atualizado a partir de:
     a) `/var/lib/cloudif/health/*.json` — plano de controle já materializado
        (`project-state-reconcile.json`, `agent-controller.json`,
        `control-plane-smoke.json`);
     b) `POST /komodo/project/audit` no Komodo agent — estado vivo do container,
        com **timeout <= 2,5 s**, concorrência limitada, deadline por rodada e
        **circuit breaker por projeto**.
3. **Degradação por stale, nunca 503.** Sem agente, o item herda o último
   retrato bom (até `MAX_STALE`) com `stale:true` + `ageSeconds`; sem nenhum
   retrato, cai nos sinais dos JSONs e devolve `agent_unavailable` — exatamente
   o contrato que a tela já sabe renderizar.
4. **GET não escreve.** O `UPDATE project_integrations` sai do caminho de
   leitura (patch em `integration-base-py.patch`). `stack_id_stale` e
   `resolved_stack_id` do agente passam a ser **expostos** no JSON, e
   opcionalmente enfileirados para um job (nunca no request).
5. **ETag/304 + cabeçalhos de frescor** (`X-CloudIFF-Stale`,
   `X-CloudIFF-Health-Age`), sem `Cache-Control` duplicado.

Garantias e limites
-------------------
* Só biblioteca padrão; Python 3.9+ (host roda 3.14.4). Não importa nada do
  Portal: é carregável isoladamente e testável sem o monólito.
* O único bloqueio possível no GET é a **primeira** chamada após o boot, e no
  máximo `COLD_WAIT_MS` (default 250 ms) à espera do snapshot inicial.
* Leitura de arquivo, rede, SQLite opcional e geração de ETag pesado acontecem
  **somente** na thread de refresh.
* Nenhum segredo é lido, guardado ou logado. O token do agente é lido do env
  file e usado apenas no header da própria chamada.

Uso (integração mínima — ver patch)
-----------------------------------
    import cloudif_health_cache as _health_cache
    _health_cache.start()                     # no import do portal (boot)

    # dentro do handler de /api/repair-dashboard:
    return _health_cache.serve(self, _rd_projects(user), _rd_can_repair(user))
"""
from __future__ import annotations

import hashlib
import json
import os
import threading
import time
import urllib.error
import urllib.request
from concurrent.futures import ThreadPoolExecutor, wait as _fut_wait

__version__ = "1.0.0"
__all__ = [
    "start", "stop", "snapshot", "dashboard", "serve", "stats",
    "set_agent_fetcher", "reset",
]

# --------------------------------------------------------------------------- #
# Configuração (tudo por ambiente; nenhum segredo)
# --------------------------------------------------------------------------- #
def _f(name: str, default: float) -> float:
    try:
        return float(os.environ.get(name, default))
    except Exception:
        return float(default)


def _i(name: str, default: int) -> int:
    try:
        return int(float(os.environ.get(name, default)))
    except Exception:
        return int(default)


HEALTH_DIR = os.environ.get("CLOUDIF_HEALTH_DIR", "/var/lib/cloudif/health")
CACHE_L2 = os.environ.get("CLOUDIF_HEALTH_CACHE_L2", "/run/cloudif/health-cache.json")
DISABLED = os.environ.get("CLOUDIF_HEALTH_DISABLE", "") not in ("", "0", "false", "False")

TTL = _f("CLOUDIF_HEALTH_TTL", 30.0)                 # validade do snapshot
MAX_STALE = _f("CLOUDIF_HEALTH_MAX_STALE", 900.0)    # idade máxima aceitável de agente
REFRESH_INTERVAL = _f("CLOUDIF_HEALTH_REFRESH_INTERVAL", 30.0)
MIN_WAKE_GAP = _f("CLOUDIF_HEALTH_MIN_WAKE_GAP", 5.0)
COLD_WAIT_MS = _i("CLOUDIF_HEALTH_COLD_WAIT_MS", 250)

AUDIT_TIMEOUT = min(2.5, _f("CLOUDIF_HEALTH_AUDIT_TIMEOUT", 2.5))   # teto rígido: 2,5 s
ROUND_DEADLINE = _f("CLOUDIF_HEALTH_ROUND_DEADLINE", 8.0)
CONCURRENCY = max(1, min(8, _i("CLOUDIF_HEALTH_CONCURRENCY", 4)))
MAX_PROJECTS = max(1, _i("CLOUDIF_HEALTH_MAX_PROJECTS", 40))

BREAKER_THRESHOLD = max(1, _i("CLOUDIF_HEALTH_BREAKER_THRESHOLD", 3))
BREAKER_WINDOW = _f("CLOUDIF_HEALTH_BREAKER_WINDOW", 30.0)
BREAKER_COOLDOWN = _f("CLOUDIF_HEALTH_BREAKER_COOLDOWN", 60.0)

# Fonte opcional: namespace `health` do readmodel já existente. Desligado por
# padrão — ligue (CLOUDIF_HEALTH_READMODEL=1) quando um job materializar o
# namespace. Leitura SEMPRE aberta em mode=ro/query_only e SOMENTE na thread de
# refresh (nunca no GET).
READMODEL_ENABLED = os.environ.get("CLOUDIF_HEALTH_READMODEL", "0") not in ("", "0", "false", "False")
READMODEL_DB = os.environ.get(
    "CLOUDIF_HEALTH_READMODEL_DB", "/var/lib/cloudif/portal/cloudif-portal-readmodel.db"
)
READMODEL_NAMESPACE = os.environ.get("CLOUDIF_HEALTH_READMODEL_NS", "health")
READMODEL_KEY = os.environ.get("CLOUDIF_HEALTH_READMODEL_KEY", "repair-items")

AGENT_ENV_FILE = os.environ.get(
    "CLOUDIF_HEALTH_AGENT_ENV", "/etc/cloudif/komodo-agent-client.env"
)
AGENT_URL_DEFAULT = "http://10.62.91.26:18098"
AGENT_AUDIT_PATH = "/komodo/project/audit"

SIGNALS_FILES = (
    "project-state-reconcile.json",
    "agent-controller.json",
    "control-plane-smoke.json",
)

# Campos do audit que compõem o item servido à tela (o resto é ruído/payload).
_AGENT_FIELDS = (
    "healthy", "state", "running", "issues", "missing_files", "terminal_ok",
    "container_name", "container_image", "container_status", "stack_name",
    "server_id", "stack_id_stale", "resolved_stack_id", "requested_stack_id",
    "terminal", "shell", "target", "terminal_target_type",
)

# --------------------------------------------------------------------------- #
# Estado do processo
# --------------------------------------------------------------------------- #
_SNAP: dict | None = None          # snapshot imutável servido ao GET
_SNAP_TS: float = 0.0              # quando o snapshot foi publicado
_AGENT: dict = {}                  # slug -> {'ok','data','error','ts','latency_ms'}
_SCOPE: dict = {}                  # slug -> {'slug','name','tenant','stack_id','service'}
_BREAKERS: dict = {}               # slug -> {'fails':[], 'opened_at':float}
_LOCK = threading.RLock()
_WAKE = threading.Event()
_STOP = threading.Event()
_THREAD: threading.Thread | None = None
_LAST_ROUND_TS: float = 0.0
_INITIAL_READY = threading.Event()
_AGENT_ENV_CACHE = {"ts": 0.0, "base": AGENT_URL_DEFAULT, "token": ""}

STATS = {
    "dashboard_calls": 0,
    "json_reads": 0,
    "agent_calls": 0,
    "agent_ok": 0,
    "agent_fail": 0,
    "agent_timeout": 0,
    "breaker_open_skips": 0,
    "rounds": 0,
    "round_errors": 0,
    "l2_writes": 0,
    "l2_reads": 0,
    "readmodel_reads": 0,
    "etag_hits": 0,
}

_AGENT_FETCH = None                # seam de teste: fn(slug, stack_id, service) -> dict


def reset() -> None:
    """Zera estado (usado por testes; não usar em produção)."""
    global _SNAP, _SNAP_TS, _AGENT, _SCOPE, _BREAKERS, _LAST_ROUND_TS, _AGENT_FETCH
    with _LOCK:
        _SNAP = None
        _SNAP_TS = 0.0
        _AGENT = {}
        _SCOPE = {}
        _BREAKERS = {}
        _LAST_ROUND_TS = 0.0
        _AGENT_FETCH = None
        _INITIAL_READY.clear()
        for k in STATS:
            STATS[k] = 0


def set_agent_fetcher(fn) -> None:
    """Seam de teste: substitui a chamada HTTP ao Komodo agent.

    `fn(slug, stack_id, service)` deve devolver o dict do audit ou levantar
    exceção. Em produção nunca é chamado (fica None).
    """
    global _AGENT_FETCH
    _AGENT_FETCH = fn


# --------------------------------------------------------------------------- #
# Leitura dos JSONs de saúde (só na thread de refresh)
# --------------------------------------------------------------------------- #
def _read_json(name: str):
    path = os.path.join(HEALTH_DIR, name)
    try:
        with open(path, encoding="utf-8") as fh:
            data = json.load(fh)
        STATS["json_reads"] += 1
        return data, None
    except Exception as exc:                                    # noqa: BLE001
        return None, str(exc)[:160]


def _age_of(name: str) -> float | None:
    try:
        return max(0.0, time.time() - os.stat(os.path.join(HEALTH_DIR, name)).st_mtime)
    except Exception:                                            # noqa: BLE001
        return None


def _load_signals() -> dict:
    """Extrai somente o que a tela precisa dos JSONs de plano de controle."""
    signals = {
        "ts": time.time(),
        "projects": {},
        "files": {},
        "platform": {},
    }

    rec, err = _read_json("project-state-reconcile.json")
    if isinstance(rec, dict):
        for row in rec.get("projects") or []:
            if not isinstance(row, dict):
                continue
            slug = str(row.get("project_slug") or "").strip()
            if not slug:
                continue
            conn = row.get("connectors") or {}
            signals["projects"][slug] = {
                "onboarding": row.get("onboarding"),
                "agent": row.get("agent"),
                "capabilities": row.get("capabilities"),
                "overall": row.get("overall"),
                "komodo": conn.get("komodo"),
                "forgejo": conn.get("forgejo"),
                "supabase": conn.get("supabase"),
                "workspace": conn.get("workspace"),
                "mcp": conn.get("mcp"),
                "tool_count": row.get("tool_count"),
            }
        signals["files"]["project-state-reconcile.json"] = {
            "ok": bool(rec.get("ok")),
            "ageSeconds": _age_of("project-state-reconcile.json"),
            "generated_at": rec.get("generated_at"),
            "last_success_at": rec.get("last_success_at"),
        }
        signals["platform"]["projects_count"] = rec.get("projects_count")
        signals["platform"]["projects_ready"] = rec.get("projects_ready")
        signals["platform"]["onboarding_missing"] = len(rec.get("onboarding_missing") or [])
        signals["platform"]["onboarding_orphans"] = len(rec.get("onboarding_orphans") or [])
        signals["platform"]["blockers"] = len(rec.get("blockers") or [])
    elif err:
        signals["files"]["project-state-reconcile.json"] = {"error": err}

    agents, err = _read_json("agent-controller.json")
    if isinstance(agents, dict):
        drift = {}
        for row in agents.get("results") or []:
            if isinstance(row, dict) and row.get("project_slug"):
                drift[str(row["project_slug"])] = {
                    "status": row.get("status"),
                    "drift": list(row.get("drift") or []),
                }
        signals["platform"]["agents"] = {
            "ok": bool(agents.get("ok")),
            "projects": agents.get("projects"),
            "aligned": agents.get("aligned"),
            "corrected": agents.get("corrected"),
            "missing": agents.get("missing"),
            "results": drift,
        }
        signals["files"]["agent-controller.json"] = {
            "ok": bool(agents.get("ok")),
            "ageSeconds": _age_of("agent-controller.json"),
            "generated_at": agents.get("generated_at"),
        }
    elif err:
        signals["files"]["agent-controller.json"] = {"error": err}

    smoke, err = _read_json("control-plane-smoke.json")
    if isinstance(smoke, dict):
        signals["platform"]["smoke"] = {
            "ok": bool(smoke.get("ok")),
            "total": smoke.get("total"),
            "passed": smoke.get("passed"),
            "failed": len(smoke.get("failed") or []),
            "at": smoke.get("at"),
        }
        signals["files"]["control-plane-smoke.json"] = {
            "ok": bool(smoke.get("ok")),
            "ageSeconds": _age_of("control-plane-smoke.json"),
            "at": smoke.get("at"),
        }
    elif err:
        signals["files"]["control-plane-smoke.json"] = {"error": err}

    return signals


# --------------------------------------------------------------------------- #
# Komodo agent: env, chamada curta, circuit breaker
# --------------------------------------------------------------------------- #
def _agent_env() -> tuple[str, str]:
    now = time.time()
    if now - _AGENT_ENV_CACHE["ts"] < 300 and _AGENT_ENV_CACHE["token"]:
        return _AGENT_ENV_CACHE["base"], _AGENT_ENV_CACHE["token"]
    base, token = AGENT_URL_DEFAULT, ""
    try:
        with open(AGENT_ENV_FILE, encoding="utf-8") as fh:
            for line in fh:
                line = line.rstrip("\n")
                if "=" in line and not line.lstrip().startswith("#"):
                    key, val = line.split("=", 1)
                    key = key.strip()
                    if key == "KOMODO_AGENT_URL":
                        base = val.strip().strip('"').strip("'") or base
                    elif key == "KOMODO_AGENT_TOKEN":
                        token = val.strip().strip('"').strip("'")
    except Exception:                                            # noqa: BLE001
        pass
    _AGENT_ENV_CACHE.update({"ts": now, "base": base.rstrip("/"), "token": token})
    return base.rstrip("/"), token


def _default_agent_fetch(slug: str, stack_id: str, service: str) -> dict:
    base, token = _agent_env()
    payload = {
        "project": slug,
        "stack_id": stack_id or "",
        "service": service or "web",
        "terminal": "cloudif-" + slug,
        "shell": "sh",
    }
    raw = json.dumps(payload).encode("utf-8")
    req = urllib.request.Request(
        base + AGENT_AUDIT_PATH,
        data=raw,
        method="POST",
        headers={
            "Content-Type": "application/json",
            "X-CloudIF-Token": token,
            "Authorization": "Bearer " + token,
        },
    )
    # Tetos rígidos: nunca herda o default de 35 s do legado.
    timeout = min(2.5, float(AUDIT_TIMEOUT))
    with urllib.request.urlopen(req, timeout=timeout) as resp:
        STATS["agent_calls"] += 1
        return json.loads(resp.read().decode("utf-8"))


def _breaker_key(slug: str) -> str:
    return slug or "_"


def _breaker_allow(slug: str) -> bool:
    now = time.time()
    st = _BREAKERS.get(_breaker_key(slug))
    if not st:
        return True
    opened = float(st.get("opened_at") or 0.0)
    if opened:
        if now - opened >= BREAKER_COOLDOWN:
            st["opened_at"] = 0.0          # meio-aberto: deixa passar uma tentativa
            st["fails"] = []
            return True
        return False
    fails = [t for t in st.get("fails") or [] if now - t <= BREAKER_WINDOW]
    st["fails"] = fails
    return len(fails) < BREAKER_THRESHOLD


def _breaker_fail(slug: str) -> None:
    now = time.time()
    st = _BREAKERS.setdefault(_breaker_key(slug), {"fails": [], "opened_at": 0.0})
    st["fails"] = [t for t in st.get("fails") or [] if now - t <= BREAKER_WINDOW]
    st["fails"].append(now)
    if len(st["fails"]) >= BREAKER_THRESHOLD:
        st["opened_at"] = now


def _breaker_ok(slug: str) -> None:
    st = _BREAKERS.get(_breaker_key(slug))
    if st:
        st["fails"] = []
        st["opened_at"] = 0.0


def _probe_one(project: dict) -> tuple[str, dict]:
    slug = str(project.get("slug") or "")
    stack_id = str(project.get("stack_id") or "")
    service = str(project.get("service") or "web")
    now = time.time()

    if not _breaker_allow(slug):
        STATS["breaker_open_skips"] += 1
        prev = _AGENT.get(slug) or {}
        out = dict(prev) if prev else {}
        out.update({"ok": False, "error": "circuit_open", "ts": prev.get("ts") or 0.0})
        return slug, out

    fetch = _AGENT_FETCH or _default_agent_fetch
    started = time.time()
    try:
        data = fetch(slug, stack_id, service)
        if not isinstance(data, dict):
            raise RuntimeError("agent_payload_not_object")
        _breaker_ok(slug)
        STATS["agent_ok"] += 1
        return slug, {
            "ok": True,
            "data": data,
            "error": "",
            "ts": time.time(),
            "latency_ms": int((time.time() - started) * 1000),
        }
    except Exception as exc:                                     # noqa: BLE001
        text = str(exc)[:160]
        is_timeout = "timed out" in text.lower() or "timeout" in text.lower()
        if is_timeout:
            STATS["agent_timeout"] += 1
        STATS["agent_fail"] += 1
        _breaker_fail(slug)
        prev = _AGENT.get(slug) or {}
        return slug, {
            "ok": False,
            "data": prev.get("data"),
            "error": text,
            "ts": prev.get("ts") or 0.0,
            "latency_ms": int((time.time() - started) * 1000),
            "last_try": now,
        }


def _probe_all(projects: list[dict]) -> dict:
    """Sonda no máximo MAX_PROJECTS, com concorrência limitada e deadline."""
    targets = [p for p in projects if str(p.get("slug") or "")][:MAX_PROJECTS]
    if not targets:
        return dict(_AGENT)
    results = dict(_AGENT)
    pool = ThreadPoolExecutor(max_workers=CONCURRENCY, thread_name_prefix="health-probe")
    try:
        futures = [pool.submit(_probe_one, p) for p in targets]
        done, pending = _fut_wait(futures, timeout=ROUND_DEADLINE)
        for fut in done:
            try:
                slug, res = fut.result()
                results[slug] = res
            except Exception:                                    # noqa: BLE001
                STATS["round_errors"] += 1
        for fut in pending:
            fut.cancel()
            STATS["agent_fail"] += 1
            STATS["agent_timeout"] += 1
    finally:
        pool.shutdown(wait=False)
    # Remove entradas de projetos que saíram do escopo (evita crescer sem limite).
    keep = {str(p.get("slug") or "") for p in targets}
    for slug in list(results):
        if slug not in keep:
            results.pop(slug, None)
    return results


# --------------------------------------------------------------------------- #
# Fonte opcional: namespace `health` do readmodel (leitura somente)
# --------------------------------------------------------------------------- #
def _read_readmodel() -> dict:
    """Lê `portal_readmodel_cache` (namespace `health`) em mode=ro, sem DDL.

    Devolve {slug: entrada}. Qualquer falha (DB ausente, lock, JSON inválido)
    devolve {} — a fonte é opcional e nunca derruba o refresh.
    """
    if not READMODEL_ENABLED or not READMODEL_DB:
        return {}
    try:
        import sqlite3

        con = sqlite3.connect(f"file:{READMODEL_DB}?mode=ro", uri=True, timeout=2.0)
        try:
            con.execute("pragma query_only=1")
            con.execute("pragma busy_timeout=2000")
            row = con.execute(
                "select payload_json,updated_at from portal_readmodel_cache "
                "where namespace=? and cache_key=?",
                (READMODEL_NAMESPACE, READMODEL_KEY),
            ).fetchone()
        finally:
            con.close()
    except Exception:                                            # noqa: BLE001
        return {}
    if not row:
        return {}
    try:
        ts = float(row[1] or 0.0)
    except Exception:                                            # noqa: BLE001
        return {}
    if not ts or time.time() - ts > MAX_STALE:
        return {}
    try:
        payload = json.loads(row[0])
    except Exception:                                            # noqa: BLE001
        return {}
    STATS["readmodel_reads"] += 1

    if isinstance(payload, dict) and "items" in payload:
        items = payload.get("items")
    else:
        items = payload
    rows: list[dict] = []
    if isinstance(items, dict):
        for key, val in items.items():
            if isinstance(val, dict):
                rows.append(dict(val, project=val.get("project") or key))
    elif isinstance(items, list):
        rows = [i for i in items if isinstance(i, dict)]

    out: dict = {}
    for row_item in rows:
        slug = str(row_item.get("project") or row_item.get("project_slug") or "").strip()
        if not slug:
            continue
        out[slug] = {
            "ok": True,
            "data": row_item,
            "error": "",
            "ts": ts,
            "latency_ms": 0,
            "source": "readmodel",
        }
    return out


# --------------------------------------------------------------------------- #
# Snapshot L2 (sobrevive a restart do portal) — só a thread de refresh escreve
# --------------------------------------------------------------------------- #
def _write_l2(snap: dict) -> None:
    if not CACHE_L2:
        return
    tmp = CACHE_L2 + ".tmp"
    try:
        os.makedirs(os.path.dirname(CACHE_L2) or ".", exist_ok=True)
        payload = {
            "ts": snap.get("ts"),
            "agent": snap.get("agent") or {},
            "signals": snap.get("signals") or {},
        }
        with open(tmp, "w", encoding="utf-8") as fh:
            json.dump(payload, fh, ensure_ascii=False, separators=(",", ":"))
        os.replace(tmp, CACHE_L2)
        STATS["l2_writes"] += 1
    except Exception:                                            # noqa: BLE001
        try:
            os.unlink(tmp)
        except Exception:                                        # noqa: BLE001
            pass


def _read_l2() -> dict | None:
    if not CACHE_L2:
        return None
    try:
        with open(CACHE_L2, encoding="utf-8") as fh:
            data = json.load(fh)
        if not isinstance(data, dict) or not data.get("ts"):
            return None
        if time.time() - float(data["ts"]) > MAX_STALE:
            return None
        STATS["l2_reads"] += 1
        return {
            "ts": float(data["ts"]),
            "agent": data.get("agent") or {},
            "signals": data.get("signals") or {},
        }
    except Exception:                                            # noqa: BLE001
        return None


# --------------------------------------------------------------------------- #
# Refresh
# --------------------------------------------------------------------------- #
def _publish(signals: dict, agent: dict) -> None:
    global _SNAP, _SNAP_TS
    snap = {
        "ts": time.time(),
        "signals": signals,
        "agent": agent,
    }
    _SNAP = snap                # swap atômico de referência (leitor não usa lock)
    _SNAP_TS = snap["ts"]
    _INITIAL_READY.set()
    _write_l2(snap)


def _refresh_round() -> None:
    global _LAST_ROUND_TS, _AGENT
    _LAST_ROUND_TS = time.time()
    STATS["rounds"] += 1
    try:
        signals = _load_signals()
    except Exception:                                            # noqa: BLE001
        STATS["round_errors"] += 1
        prev = (_SNAP or {}).get("signals") or {"ts": time.time(), "projects": {}, "files": {}, "platform": {}}
        signals = prev

    with _LOCK:
        scope = list(_SCOPE.values())
    # Publica já os sinais dos JSONs: a tela tem conteúdo antes do agente.
    _publish(signals, dict(_AGENT))

    try:
        agent = _probe_all(scope)
    except Exception:                                            # noqa: BLE001
        STATS["round_errors"] += 1
        agent = dict(_AGENT)
    # Preenche buracos com o namespace `health` do readmodel, se habilitado.
    if READMODEL_ENABLED:
        try:
            rm = _read_readmodel()
        except Exception:                                        # noqa: BLE001
            rm = {}
        for slug in list(agent):
            if not (agent[slug] or {}).get("data") and slug in rm:
                agent[slug] = rm[slug]
    with _LOCK:
        _AGENT = agent
    _publish(signals, agent)


def _refresher() -> None:
    while not _STOP.is_set():
        try:
            _refresh_round()
        except Exception:                                        # noqa: BLE001
            STATS["round_errors"] += 1
        _WAKE.wait(timeout=max(1.0, REFRESH_INTERVAL))
        _WAKE.clear()


def start() -> None:
    """Idempotente. Começa o refresher e publica o L2, se existir."""
    global _THREAD, _SNAP, _AGENT
    if DISABLED:
        return
    with _LOCK:
        if _THREAD is not None and _THREAD.is_alive():
            return
        if _SNAP is None:
            cached = _read_l2()
            if cached:
                _SNAP = cached
                _AGENT = dict(cached.get("agent") or {})
                _INITIAL_READY.set()
        _STOP.clear()
        _THREAD = threading.Thread(target=_refresher, name="health-cache", daemon=True)
        _THREAD.start()


def stop() -> None:
    _STOP.set()
    _WAKE.set()


def snapshot() -> dict | None:
    return _SNAP


def stats() -> dict:
    with _LOCK:
        out = dict(STATS)
    out.update({
        "snapshot_age_s": round(time.time() - _SNAP_TS, 3) if _SNAP_TS else None,
        "scope_projects": len(_SCOPE),
        "breaker_open": sorted(k for k, v in _BREAKERS.items() if v.get("opened_at")),
        "agent_entries": len(_AGENT),
        "version": __version__,
    })
    return out


# --------------------------------------------------------------------------- #
# Merge sinal -> item
# --------------------------------------------------------------------------- #
def _signals_issues(sig: dict) -> list[str]:
    issues: list[str] = []
    if not isinstance(sig, dict) or not sig:
        return issues
    komodo = str(sig.get("komodo") or "").lower()
    if komodo == "error":
        issues.append("komodo_error")
    elif komodo in ("planned", "pending"):
        issues.append("komodo_not_ready")
    if str(sig.get("onboarding") or "").lower() == "error":
        issues.append("onboarding_error")
    if str(sig.get("overall") or "").lower() in ("attention", "error"):
        issues.append("control_plane_attention")
    return issues


def _item(project: dict, snap: dict | None, can_repair: bool, now: float) -> dict:
    slug = str(project.get("slug") or "")
    stack_id = str(project.get("stack_id") or "")
    item = {
        "project": slug,
        "name": project.get("name") or slug,
        "tenant": project.get("tenant") or "",
        "stack_id": stack_id,
        "service": project.get("service") or "web",
        "can_repair": bool(can_repair),
    }
    signals = (snap or {}).get("signals") or {}
    sig = (signals.get("projects") or {}).get(slug) or {}
    agent = (snap or {}).get("agent") or {}
    entry = agent.get(slug) or {}

    if not stack_id:
        # Fato de escopo (não depende do agente): não é stale, é definitivo.
        item.update({"healthy": False, "issues": ["missing_stack_id"], "state": "unlinked",
                     "health_source": "scope", "stale": False, "ageSeconds": 0})
    else:
        data = entry.get("data") if isinstance(entry.get("data"), dict) else None
        if data:
            item.update({k: data[k] for k in _AGENT_FIELDS if k in data})
            item["issues"] = list(data.get("issues") or [])
            item["missing_files"] = list(data.get("missing_files") or [])
            age = max(0.0, now - float(entry.get("ts") or 0.0))
            item["health_source"] = str(entry.get("source") or "agent")
            item["ageSeconds"] = int(age)
            # Sondagem atual falhou => o dado é do round anterior: é stale mesmo
            # que a idade ainda caiba no TTL.
            item["stale"] = bool(age > TTL or not entry.get("ok"))
            if not entry.get("ok") and entry.get("error"):
                item["last_agent_error"] = entry["error"]
        else:
            issues = ["agent_unavailable"] + _signals_issues(sig)
            item.update({
                "healthy": False,
                "issues": issues,
                "missing_files": [],
                "state": "unknown",
                "error": str(entry.get("error") or "agent_indisponivel")[:160],
                "health_source": "json" if sig else "none",
                "stale": True,
                "ageSeconds": None,
            })

    if sig:
        item["signals"] = {
            "komodo": sig.get("komodo"),
            "onboarding": sig.get("onboarding"),
            "agent": sig.get("agent"),
            "overall": sig.get("overall"),
        }
        items_age = ((signals.get("files") or {}).get("project-state-reconcile.json") or {}).get("ageSeconds")
        if items_age is not None:
            item["signalsAgeSeconds"] = int(items_age)
    return item


def dashboard(projects: list[dict], can_repair: bool = False) -> dict:
    """Monta o payload de /api/repair-dashboard SEM rede, SEM arquivo, SEM SQL."""
    STATS["dashboard_calls"] += 1
    now = time.time()

    snap = _SNAP
    if snap is None and DISABLED:
        snap = None
    elif snap is None:
        _INITIAL_READY.wait(timeout=max(0, COLD_WAIT_MS) / 1000.0)
        snap = _SNAP

    _register_scope(projects)
    _maybe_wake()

    items = [_item(p, snap, can_repair, now) for p in (projects or [])]
    age = int(now - snap["ts"]) if snap else None
    # `stale` de topo = dado degradado (snapshot velho OU algum item sem agente).
    stale = bool(age is None or age > TTL or any(i.get("stale") for i in items))

    # 'scope' (projeto sem stack) não é fonte de saúde: fica fora da agregação.
    sources_used = {i.get("health_source") for i in items if i.get("health_source")} - {"scope"}
    if sources_used == {"agent"}:
        health_source = "agent"
    elif "agent" in sources_used:
        health_source = "mixed"
    elif "readmodel" in sources_used:
        health_source = "readmodel"
    elif sources_used:
        health_source = "json"
    else:
        health_source = "none"

    agent_block = (snap or {}).get("agent") or {}
    probed = len(agent_block)
    ok_count = sum(1 for e in agent_block.values() if e.get("ok"))
    return {
        "ok": True,
        "items": items,
        "can_repair": bool(can_repair),
        "stale": bool(stale),
        "ageSeconds": age,
        "generated_at": _iso(now),
        "snapshot_at": _iso((snap or {}).get("ts")),
        "health_source": health_source,
        "degraded": bool(stale),
        "sources": {
            "health_dir": HEALTH_DIR,
            "files": (snap or {}).get("signals", {}).get("files") or {},
            "agent": {
                "probed": probed,
                "ok": ok_count,
                "failed": max(0, probed - ok_count),
                "breaker_open": sorted(k for k, v in _BREAKERS.items() if v.get("opened_at")),
                "timeout_seconds": round(AUDIT_TIMEOUT, 2),
                "concurrency": CONCURRENCY,
            },
        },
        "platform": (snap or {}).get("signals", {}).get("platform") or {},
    }


def _iso(ts) -> str | None:
    if not ts:
        return None
    try:
        return time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime(float(ts)))
    except Exception:                                            # noqa: BLE001
        return None


def _register_scope(projects: list[dict]) -> None:
    changed = False
    for p in projects or []:
        slug = str(p.get("slug") or "")
        if not slug:
            continue
        entry = {
            "slug": slug,
            "name": p.get("name") or slug,
            "tenant": p.get("tenant") or "",
            "stack_id": str(p.get("stack_id") or ""),
            "service": p.get("service") or "web",
        }
        if _SCOPE.get(slug) != entry:
            _SCOPE[slug] = entry
            changed = True
    if changed:
        _maybe_wake(force=True)


def _maybe_wake(force: bool = False) -> None:
    """Pede uma rodada ao refresher sem bloquear o GET (throttle incluso)."""
    if DISABLED:
        return
    now = time.time()
    if not force and _SNAP_TS and (now - _SNAP_TS) <= TTL:
        return
    if now - _LAST_ROUND_TS < MIN_WAKE_GAP:
        return
    _WAKE.set()


# --------------------------------------------------------------------------- #
# Adapter HTTP (ETag/304 + frescor), sem depender do monólito
# --------------------------------------------------------------------------- #
def _etag_basis(payload: dict) -> bytes:
    basis = {
        "items": payload.get("items") or [],
        "can_repair": payload.get("can_repair"),
    }
    return json.dumps(basis, ensure_ascii=False, sort_keys=True, separators=(",", ":")).encode("utf-8")


def serve(handler, projects: list[dict], can_repair: bool = False) -> bool:
    """Escreve a resposta em `handler` (BaseHTTPRequestHandler). Devolve True."""
    payload = dashboard(projects, can_repair)
    body = json.dumps(payload, ensure_ascii=False, separators=(",", ":")).encode("utf-8")
    etag = '"' + hashlib.sha256(_etag_basis(payload)).hexdigest()[:32] + '"'

    try:
        inm = str((getattr(handler, "headers", None) or {}).get("If-None-Match") or "")
    except Exception:                                            # noqa: BLE001
        inm = ""
    if inm and etag in inm:
        STATS["etag_hits"] += 1
        handler.send_response(304)
        handler.send_header("ETag", etag)
        handler.send_header("Cache-Control", "no-store")
        handler.send_header("Vary", "X-authentik-username")
        handler.end_headers()
        return True

    handler.send_response(200)
    handler.send_header("Content-Type", "application/json; charset=utf-8")
    handler.send_header("Cache-Control", "no-store")
    handler.send_header("ETag", etag)
    handler.send_header("Vary", "X-authentik-username")
    if payload.get("stale"):
        handler.send_header("X-CloudIFF-Stale", "1")
    handler.send_header("X-CloudIFF-Health-Age", str(payload.get("ageSeconds") or 0))
    handler.send_header("X-CloudIFF-Health-Source", str(payload.get("health_source") or "none"))
    handler.send_header("Content-Length", str(len(body)))
    handler.end_headers()
    handler.wfile.write(body)
    return True


def items_from_json(projects: list[dict], can_repair: bool = False) -> list[dict]:
    """Fallback puro para uso em `except` (mantém a rota viva sem agente).

    Nunca chama rede. Se nem o snapshot existir, devolve itens `unknown` com
    `agent_unavailable` — o mesmo contrato de hoje.
    """
    return [_item(p, _SNAP, can_repair, time.time()) for p in (projects or [])]


# --------------------------------------------------------------------------- #
# CLI de inspeção: python3 cloudif_health_cache.py [--once]
# --------------------------------------------------------------------------- #
def _cli() -> int:
    import argparse
    import sys

    ap = argparse.ArgumentParser(description="Inspeciona o read model de saúde.")
    ap.add_argument("--slug", action="append", default=[], help="projeto no escopo (repetível)")
    ap.add_argument("--stack", default="", help="stack_id aplicado a todos os slugs")
    ap.add_argument("--once", action="store_true", help="só imprime o snapshot local, sem rede")
    args = ap.parse_args()

    if args.once:
        print(json.dumps({
            "snapshot_age_s": round(time.time() - _SNAP_TS, 3) if _SNAP_TS else None,
            "signals_projects": sorted((( _SNAP or {}).get("signals") or {}).get("projects") or {}),
            "agent_entries": sorted((( _SNAP or {}).get("agent") or {})),
            "l2": CACHE_L2,
            "stats": stats(),
        }, ensure_ascii=False, indent=2))
        return 0

    slugs = list(args.slug)
    if not slugs:
        signals = _load_signals()
        slugs = sorted((signals.get("projects") or {}).keys())
    projects = [
        {"slug": s, "name": s, "tenant": "", "stack_id": args.stack, "service": "web"}
        for s in slugs
    ]
    set_agent_fetcher(lambda slug, stack, service: {"healthy": True, "state": "running", "issues": [], "debug": True})
    start()
    time.sleep(0.05)
    payload = dashboard(projects, can_repair=True)
    json.dump(payload, sys.stdout, ensure_ascii=False, indent=1)
    sys.stdout.write("\n")
    return 0


if __name__ == "__main__":
    raise SystemExit(_cli())
