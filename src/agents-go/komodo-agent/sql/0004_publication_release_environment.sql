-- 0004 — environment metadata on production releases (v144 publication flow).
-- Safe to apply after 0003 on an existing schema; does not touch data.
-- The legacy SQLite stage_production_releases table already carries these
-- columns (environment_revision, environment_digest, created_by); the v144
-- publication/release handler persists them on the active release row.
begin;

alter table cloudiff_executor.stage_production_releases
    add column if not exists environment_revision integer not null default 0,
    add column if not exists environment_digest text not null default '',
    add column if not exists created_by text not null default '';

comment on column cloudiff_executor.stage_production_releases.environment_revision is
    'Environment revision frozen with the publication release (v144).';
comment on column cloudiff_executor.stage_production_releases.environment_digest is
    'Environment digest frozen with the publication release (v144).';
comment on column cloudiff_executor.stage_production_releases.created_by is
    'Actor that created the release row (legacy created_by).';

commit;
