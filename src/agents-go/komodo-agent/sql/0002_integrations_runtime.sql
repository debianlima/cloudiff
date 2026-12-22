-- 0002 — legacy integration runtime columns.
-- Safe to apply after 0001 on an existing schema; does not touch data.
begin;

alter table cloudiff_executor.integrations
    add column if not exists public_number integer default 0,
    add column if not exists active_deploy integer default 0,
    add column if not exists runtime_template text default 'node22',
    add column if not exists php_version text default '8.3';

comment on column cloudiff_executor.integrations.public_number is
    'Legacy project public number; 0 means unset.';
comment on column cloudiff_executor.integrations.active_deploy is
    'Legacy active deployment number; 0 means unset.';

commit;
