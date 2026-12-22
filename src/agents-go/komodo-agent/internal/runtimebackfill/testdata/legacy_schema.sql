-- Fixture: legacy SQLite schema for the six runtime tables.
-- Mirrors cloudif-komodo-agent.py _cloudif_v143_ensure_schema (5236-5266)
-- plus the three v144 project_preview_state columns (6040-6044).
-- Only the column names and table names are parsed by the tests; types and
-- defaults document the legacy contract.

create table if not exists publication_runtimes (
  project text not null,
  public_number integer not null,
  deploy_number integer not null,
  stack_id text not null default '',
  stack_name text not null default '',
  container text not null default '',
  commit_sha text not null default '',
  status text not null default '',
  is_active integer not null default 0,
  updated_at text not null,
  primary key (project, deploy_number)
);

create table if not exists project_member_terminals (
  project text not null,
  username text not null,
  stack_id text not null,
  terminal text not null,
  target_json text not null,
  updated_at text not null,
  primary key (project, username, stack_id)
);

create table if not exists project_base_state (
  project text primary key,
  public_number integer not null,
  workspace_container text not null,
  current_revision integer not null default 0,
  current_image text not null default '',
  current_image_id text not null default '',
  runtime_template text not null default '',
  php_version text not null default '',
  updated_at text not null,
  updated_by text not null default ''
);

create table if not exists project_base_revisions (
  project text not null,
  revision integer not null,
  image text not null,
  image_id text not null,
  runtime_template text not null default '',
  php_version text not null default '',
  created_at text not null,
  created_by text not null default '',
  primary key (project, revision)
);

create table if not exists project_preview_state (
  project text primary key,
  public_number integer not null,
  generation integer not null default 1,
  container text not null default '',
  source_image text not null default '',
  source_image_id text not null default '',
  startup_json text not null default '{}',
  workspace_path text not null default '',
  status text not null default '',
  git_sync_status text not null default '',
  git_sync_message text not null default '',
  git_head text not null default '',
  environment_revision integer not null default 0,
  environment_digest text not null default '',
  updated_at text not null,
  updated_by text not null default '',
  stack_id text not null default '',
  stack_name text not null default '',
  git_branch text not null default ''
);

create table if not exists stage_production_releases (
  project text not null,
  public_number integer not null,
  publication_number integer not null,
  candidate_number integer not null,
  deploy_number integer not null,
  image text not null,
  image_id text not null,
  container text not null,
  status text not null default '',
  is_active integer not null default 0,
  environment_revision integer not null default 0,
  environment_digest text not null default '',
  created_at text not null,
  created_by text not null default '',
  updated_at text not null,
  primary key (project, publication_number)
);
