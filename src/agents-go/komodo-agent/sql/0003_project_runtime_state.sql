-- 0003 — runtime state required by the Komodo routes that remain 501.
-- Reviewed migration; the agent never applies DDL at runtime.
begin;

create table if not exists cloudiff_executor.project_base_state (
    project             text primary key,
    public_number       integer not null default 0,
    workspace_container text not null default '',
    current_revision    integer not null default 0,
    current_image       text not null default '',
    current_image_id    text not null default '',
    runtime_template    text not null default '',
    php_version         text not null default '',
    updated_at          text not null default '',
    updated_by          text not null default ''
);

create table if not exists cloudiff_executor.project_base_revisions (
    project          text not null,
    revision         integer not null,
    image            text not null default '',
    image_id         text not null default '',
    runtime_template text not null default '',
    php_version      text not null default '',
    created_at       text not null default '',
    created_by       text not null default '',
    primary key (project, revision)
);

create table if not exists cloudiff_executor.project_preview_state (
    project              text primary key,
    public_number        integer not null default 0,
    generation           integer not null default 1,
    container            text not null default '',
    source_image         text not null default '',
    source_image_id      text not null default '',
    startup_json         text not null default '{}',
    workspace_path       text not null default '',
    status               text not null default '',
    git_sync_status      text not null default 'unknown',
    git_sync_message     text not null default '',
    git_head             text not null default '',
    environment_revision integer not null default 0,
    environment_digest   text not null default '',
    updated_at           text not null default '',
    updated_by           text not null default '',
    stack_id             text not null default '',
    stack_name           text not null default '',
    git_branch           text not null default ''
);

create table if not exists cloudiff_executor.publication_runtimes (
    project        text not null,
    public_number  integer not null,
    deploy_number  integer not null,
    stack_id       text not null default '',
    stack_name     text not null default '',
    container      text not null default '',
    image          text not null default '',
    image_id       text not null default '',
    status         text not null default '',
    is_active      integer not null default 0,
    created_at     timestamptz not null default now(),
    updated_at     timestamptz not null default now(),
    primary key (project, public_number, deploy_number)
);

create index if not exists publication_runtimes_active_idx
    on cloudiff_executor.publication_runtimes (project, public_number, is_active);

create table if not exists cloudiff_executor.stage_production_releases (
    project            text not null,
    public_number      integer not null,
    publication_number integer not null,
    candidate_number   integer,
    deploy_number      integer,
    image              text not null default '',
    image_id           text not null default '',
    container          text not null default '',
    status             text not null default '',
    is_active          integer not null default 0,
    created_at         timestamptz not null default now(),
    updated_at         timestamptz not null default now(),
    primary key (project, publication_number)
);

create index if not exists stage_production_releases_lookup_idx
    on cloudiff_executor.stage_production_releases (project, public_number, status, is_active);

create table if not exists cloudiff_executor.project_member_terminals (
    project    text not null,
    username   text not null,
    stack_id   text not null default '',
    updated_at timestamptz not null default now(),
    primary key (project, username)
);

commit;
