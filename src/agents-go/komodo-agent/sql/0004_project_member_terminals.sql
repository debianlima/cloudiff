-- 0004 — project_member_terminals aligned with the legacy membership
-- reconcile contract (effective cloudif_project_membership_reconcile, 6622).
--
-- 0003 created the table with only (project, username, stack_id, updated_at)
-- and primary key (project, username). The legacy handler stores one terminal
-- per (project, username, stack_id) target and persists the Komodo terminal
-- name plus its target descriptor so a later reconcile can DeleteTerminal on
-- the exact target. This migration adds those columns and widens the primary
-- key; no row is dropped.
--
-- The agent never runs DDL at runtime; apply this with the reviewed migration
-- job after 0003.
begin;

alter table cloudiff_executor.project_member_terminals
    add column if not exists terminal text not null default '',
    add column if not exists target_json text not null default '{}';

alter table cloudiff_executor.project_member_terminals
    drop constraint if exists project_member_terminals_pkey;

alter table cloudiff_executor.project_member_terminals
    add primary key (project, username, stack_id);

commit;
