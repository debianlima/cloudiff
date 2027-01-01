"""Additive SQLite schema for P2/P3 (Dokploy-imported patterns, own implementation).

Only CREATE TABLE/INDEX IF NOT EXISTS + additive ALTERs on brand-new tables.
Calling ``ensure_schema`` twice is a no-op. No existing CloudIFF table is altered.
"""
from __future__ import annotations

import sqlite3
from typing import Any

from .common import now_utc, transaction

SCHEMA_VERSION = "p2-1"

DDL = """
CREATE TABLE IF NOT EXISTS p2_meta (
  key TEXT PRIMARY KEY,
  value TEXT NOT NULL
);

-- P2: versionamento/rollback (snapshot sem segredos) -----------------------
CREATE TABLE IF NOT EXISTS deploy_versions (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  project_slug TEXT NOT NULL,
  version_serial INTEGER NOT NULL,
  version_label TEXT NOT NULL,
  stage_code TEXT NOT NULL DEFAULT 'H',
  commit_sha TEXT NOT NULL DEFAULT '',
  image TEXT NOT NULL DEFAULT '',
  image_digest TEXT NOT NULL DEFAULT '',
  config_hash TEXT NOT NULL,
  config_snapshot TEXT NOT NULL DEFAULT '{}',
  status TEXT NOT NULL DEFAULT 'created',
  is_active INTEGER NOT NULL DEFAULT 0,
  notes TEXT NOT NULL DEFAULT '',
  created_by TEXT NOT NULL DEFAULT '',
  created_at TEXT NOT NULL,
  activated_at TEXT,
  UNIQUE(project_slug, version_serial),
  UNIQUE(project_slug, version_label)
);
CREATE UNIQUE INDEX IF NOT EXISTS ux_deploy_versions_active
  ON deploy_versions(project_slug, stage_code) WHERE is_active = 1;
CREATE INDEX IF NOT EXISTS ix_deploy_versions_project_stage
  ON deploy_versions(project_slug, stage_code, version_serial);

CREATE TABLE IF NOT EXISTS deploy_version_events (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  created_at TEXT NOT NULL,
  project_slug TEXT NOT NULL,
  version_serial INTEGER,
  version_label TEXT NOT NULL DEFAULT '',
  event TEXT NOT NULL,
  actor TEXT NOT NULL DEFAULT '',
  detail_json TEXT NOT NULL DEFAULT '{}'
);
CREATE INDEX IF NOT EXISTS ix_deploy_version_events_project
  ON deploy_version_events(project_slug, id);

-- P2: backups com retenção/restore (credenciais só por referência) ---------
CREATE TABLE IF NOT EXISTS backup_destinations (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  name TEXT NOT NULL UNIQUE,
  kind TEXT NOT NULL DEFAULT 's3',
  endpoint TEXT NOT NULL DEFAULT '',
  bucket TEXT NOT NULL DEFAULT '',
  region TEXT NOT NULL DEFAULT '',
  prefix TEXT NOT NULL DEFAULT '',
  credentials_ref TEXT NOT NULL,
  enabled INTEGER NOT NULL DEFAULT 1,
  created_by TEXT NOT NULL DEFAULT '',
  created_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS backup_policies (
  project_slug TEXT PRIMARY KEY,
  enabled INTEGER NOT NULL DEFAULT 1,
  cron TEXT NOT NULL DEFAULT '0 3 * * *',
  timezone TEXT NOT NULL DEFAULT 'UTC',
  keep_latest_count INTEGER NOT NULL DEFAULT 7,
  kinds_json TEXT NOT NULL DEFAULT '["database"]',
  destination_id INTEGER,
  prefix TEXT NOT NULL DEFAULT '',
  updated_by TEXT NOT NULL DEFAULT '',
  updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS backup_artifacts (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  project_slug TEXT NOT NULL,
  kind TEXT NOT NULL DEFAULT 'database',
  destination_id INTEGER,
  filename TEXT NOT NULL,
  object_key TEXT NOT NULL DEFAULT '',
  size_bytes INTEGER NOT NULL DEFAULT 0,
  sha256 TEXT NOT NULL DEFAULT '',
  status TEXT NOT NULL DEFAULT 'ok',
  verified INTEGER NOT NULL DEFAULT 0,
  created_by TEXT NOT NULL DEFAULT '',
  created_at TEXT NOT NULL,
  pruned_at TEXT,
  meta_json TEXT NOT NULL DEFAULT '{}'
);
CREATE INDEX IF NOT EXISTS ix_backup_artifacts_project_kind
  ON backup_artifacts(project_slug, kind, status, id);

CREATE TABLE IF NOT EXISTS restore_jobs (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  backup_id INTEGER NOT NULL,
  project_slug TEXT NOT NULL,
  target TEXT NOT NULL DEFAULT '',
  status TEXT NOT NULL DEFAULT 'queued',
  requested_by TEXT NOT NULL DEFAULT '',
  created_at TEXT NOT NULL,
  started_at TEXT,
  finished_at TEXT,
  detail_json TEXT NOT NULL DEFAULT '{}'
);

CREATE TABLE IF NOT EXISTS restore_drills (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  restore_job_id INTEGER,
  backup_id INTEGER,
  project_slug TEXT NOT NULL,
  status TEXT NOT NULL,
  result_json TEXT NOT NULL DEFAULT '{}',
  created_at TEXT NOT NULL
);

-- P2: métricas com rollups/retenção ----------------------------------------
CREATE TABLE IF NOT EXISTS metric_samples (
  node TEXT NOT NULL,
  metric TEXT NOT NULL,
  project TEXT NOT NULL DEFAULT '',
  ts INTEGER NOT NULL,
  value REAL NOT NULL,
  PRIMARY KEY(node, metric, project, ts)
);

CREATE TABLE IF NOT EXISTS metric_rollups (
  kind TEXT NOT NULL,
  bucket_start INTEGER NOT NULL,
  node TEXT NOT NULL,
  metric TEXT NOT NULL,
  project TEXT NOT NULL DEFAULT '',
  avg REAL NOT NULL,
  min REAL NOT NULL,
  max REAL NOT NULL,
  sum REAL NOT NULL,
  count INTEGER NOT NULL,
  PRIMARY KEY(kind, bucket_start, node, metric, project)
);
CREATE INDEX IF NOT EXISTS ix_metric_rollups_lookup
  ON metric_rollups(node, metric, kind, bucket_start);

-- P2: capacity check -------------------------------------------------------
CREATE TABLE IF NOT EXISTS capacity_checks (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  created_at TEXT NOT NULL,
  node TEXT NOT NULL,
  project_slug TEXT NOT NULL DEFAULT '',
  stage_code TEXT NOT NULL DEFAULT '',
  request_json TEXT NOT NULL DEFAULT '{}',
  verdict TEXT NOT NULL,
  reasons_json TEXT NOT NULL DEFAULT '[]',
  evidence_json TEXT NOT NULL DEFAULT '{}'
);

-- P2: ACL ação×recurso + 2FA + API keys escopadas --------------------------
CREATE TABLE IF NOT EXISTS acl_grants (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  subject_type TEXT NOT NULL CHECK(subject_type IN ('user','group','api_key')),
  subject TEXT NOT NULL,
  resource_type TEXT NOT NULL,
  resource_id TEXT NOT NULL DEFAULT '*',
  actions_json TEXT NOT NULL DEFAULT '[]',
  role TEXT NOT NULL DEFAULT '',
  created_by TEXT NOT NULL DEFAULT '',
  created_at TEXT NOT NULL,
  UNIQUE(subject_type, subject, resource_type, resource_id)
);

CREATE TABLE IF NOT EXISTS acl_audit (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  ts TEXT NOT NULL,
  subject TEXT NOT NULL,
  action TEXT NOT NULL,
  resource_type TEXT NOT NULL,
  resource_id TEXT NOT NULL DEFAULT '',
  allowed INTEGER NOT NULL,
  reason TEXT NOT NULL DEFAULT '',
  detail_json TEXT NOT NULL DEFAULT '{}'
);
CREATE INDEX IF NOT EXISTS ix_acl_audit_ts ON acl_audit(ts);

CREATE TABLE IF NOT EXISTS api_keys (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  key_id TEXT NOT NULL UNIQUE,
  name TEXT NOT NULL,
  owner TEXT NOT NULL,
  scopes_json TEXT NOT NULL DEFAULT '[]',
  project_scope TEXT NOT NULL DEFAULT '*',
  key_hash TEXT NOT NULL,
  two_factor_attested INTEGER NOT NULL DEFAULT 0,
  created_at TEXT NOT NULL,
  expires_at TEXT,
  last_used_at TEXT,
  revoked_at TEXT,
  revoked_by TEXT NOT NULL DEFAULT ''
);

CREATE TABLE IF NOT EXISTS user_security (
  username TEXT PRIMARY KEY,
  totp_enrolled INTEGER NOT NULL DEFAULT 0,
  webauthn_count INTEGER NOT NULL DEFAULT 0,
  require_2fa INTEGER NOT NULL DEFAULT 0,
  updated_at TEXT NOT NULL
);

-- P2: schedules declarativos ----------------------------------------------
CREATE TABLE IF NOT EXISTS schedules (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  project_slug TEXT NOT NULL,
  name TEXT NOT NULL,
  scope TEXT NOT NULL CHECK(scope IN ('project','environment','app','host')),
  target TEXT NOT NULL DEFAULT '',
  cron TEXT NOT NULL,
  timezone TEXT NOT NULL DEFAULT 'UTC',
  shell TEXT NOT NULL DEFAULT 'sh' CHECK(shell IN ('bash','sh')),
  command TEXT NOT NULL DEFAULT '',
  enabled INTEGER NOT NULL DEFAULT 1,
  created_by TEXT NOT NULL DEFAULT '',
  created_at TEXT NOT NULL,
  updated_at TEXT NOT NULL,
  last_run_at TEXT,
  next_run_at TEXT,
  UNIQUE(project_slug, name)
);

CREATE TABLE IF NOT EXISTS schedule_runs (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  schedule_id INTEGER NOT NULL,
  started_at TEXT NOT NULL,
  finished_at TEXT,
  status TEXT NOT NULL DEFAULT 'running',
  exit_code INTEGER,
  output_excerpt TEXT NOT NULL DEFAULT '',
  triggered_by TEXT NOT NULL DEFAULT ''
);

-- P3: histórico de import de bundle ---------------------------------------
CREATE TABLE IF NOT EXISTS bundle_imports (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  created_at TEXT NOT NULL,
  format TEXT NOT NULL DEFAULT '',
  version INTEGER NOT NULL DEFAULT 0,
  actor TEXT NOT NULL DEFAULT '',
  dry_run INTEGER NOT NULL DEFAULT 1,
  project_slug TEXT NOT NULL DEFAULT '',
  result_json TEXT NOT NULL DEFAULT '{}'
);
"""


def ensure_schema(con: sqlite3.Connection) -> dict[str, Any]:
    """Create the additive P2/P3 schema. Idempotent."""
    before = {
        row[0]
        for row in con.execute(
            "SELECT name FROM sqlite_master WHERE type='table'"
        ).fetchall()
    }
    con.executescript(DDL)  # executescript commits any pending transaction first
    try:
        row = con.execute("SELECT value FROM p2_meta WHERE key='schema_version'").fetchone()
        previous = row[0] if row else ""
        if previous != SCHEMA_VERSION:
            con.execute(
                "INSERT INTO p2_meta(key,value) VALUES('schema_version',?) "
                "ON CONFLICT(key) DO UPDATE SET value=excluded.value",
                (SCHEMA_VERSION,),
            )
            con.execute(
                "INSERT INTO p2_meta(key,value) VALUES('migrated_at',?) "
                "ON CONFLICT(key) DO UPDATE SET value=excluded.value",
                (now_utc(),),
            )
            con.commit()
    except Exception:
        con.rollback()
        raise
    after = {
        row[0]
        for row in con.execute(
            "SELECT name FROM sqlite_master WHERE type='table'"
        ).fetchall()
    }
    created = sorted(after - before)
    return {
        "ok": True,
        "schema_version": SCHEMA_VERSION,
        "previous_version": previous,
        "created_tables": created,
        "changed": previous != SCHEMA_VERSION,
    }
