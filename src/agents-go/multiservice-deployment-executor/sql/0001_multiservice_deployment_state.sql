-- CloudIFF multiservice-deployment-executor — PostgreSQL state schema
-- PostgreSQL 16+. Apply with a reviewed migration job: the agent never runs DDL.
--
-- The tables mirror deployments.db one to one (MIGRATION.md §5):
--   deployments        -> multiservice_deployments
--   runtime_states     -> multiservice_runtime_states
--   compose_snapshots  -> multiservice_compose_snapshots
--   deployment_promotions -> multiservice_promotions
-- Timestamps stay Unix seconds, matching the JSON document and the Python rows.

begin;

create schema if not exists cloudiff_executor;

create table if not exists cloudiff_executor.multiservice_deployments (
    deployment_id      text primary key,
    project_slug       text not null,
    environment        text not null,
    build_job_id       text not null default '',
    plan_digest        text not null default '',
    build_plan_digest  text not null default '',
    config_revision    integer not null default 0,
    config_digest      text not null default '',
    toolchain_digest   text not null default '',
    archive_sha256     text not null default '',
    variables_digest   text not null default '',
    status             text not null,
    services_json      text not null default '[]',
    routes_json        text not null default '[]',
    error_json         text not null default '{}',
    snapshot_id        text not null default '',
    created_at         bigint not null,
    updated_at         bigint not null
);
create index if not exists multiservice_deployments_project_idx
    on cloudiff_executor.multiservice_deployments (project_slug, environment, status);
create index if not exists multiservice_deployments_snapshot_idx
    on cloudiff_executor.multiservice_deployments (snapshot_id, status);

create table if not exists cloudiff_executor.multiservice_runtime_states (
    project_slug                text not null,
    environment                 text not null,
    deployment_id               text not null default '',
    status                      text not null default '',
    config_revision             integer not null default 0,
    config_digest               text not null default '',
    toolchain_digest            text not null default '',
    build_environment_digest    text not null default '',
    runtime_environment_digest  text not null default '',
    environment_digest          text not null default '',
    build_job_id                text not null default '',
    variable_names_json         text not null default '[]',
    updated_at                  bigint not null,
    primary key (project_slug, environment)
);
create index if not exists multiservice_runtime_states_deployment_idx
    on cloudiff_executor.multiservice_runtime_states (deployment_id);

create table if not exists cloudiff_executor.multiservice_compose_snapshots (
    snapshot_id      text primary key,
    project_slug     text not null,
    source_digest    text not null default '',
    snapshot_digest  text not null default '',
    source_commit    text not null default '',
    edge_service     text not null default '',
    edge_port        integer not null default 0,
    manifest_json    text not null default '{}',
    status           text not null,
    created_at       bigint not null
);
create index if not exists multiservice_compose_snapshots_status_idx
    on cloudiff_executor.multiservice_compose_snapshots (status);

create table if not exists cloudiff_executor.multiservice_promotions (
    id                         bigint generated always as identity primary key,
    deployment_id              text not null,
    project_slug               text not null,
    from_environment           text not null,
    to_environment             text not null,
    snapshot_id                text not null default '',
    container_identity_digest  text not null default '',
    promoted_at                bigint not null
);
create index if not exists multiservice_promotions_deployment_idx
    on cloudiff_executor.multiservice_promotions (deployment_id, promoted_at);

comment on schema cloudiff_executor is
    'CloudIFF agent state. The legacy SQLite file stays read-only until exported.';
comment on table cloudiff_executor.multiservice_deployments is
    'One row per deployment record; services/routes/error keep the legacy JSON.';
comment on table cloudiff_executor.multiservice_runtime_states is
    'Current deployment per project+environment; variable names only, never values.';
comment on table cloudiff_executor.multiservice_compose_snapshots is
    'Compose/preview snapshot records; payload stays on disk under compose-snapshots/.';
comment on table cloudiff_executor.multiservice_promotions is
    'Append-only homologation -> production promotion log.';

commit;
