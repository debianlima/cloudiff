#!/usr/bin/env python3
"""Sincroniza o snapshot read-only do control plane a partir do portal.

Correcao 2026-12-22: preserva o papel real de project_acl (viewer/developer/
maintainer) em vez de rebaixar todo mundo para viewer; o dono do projeto
continua como owner. tenant_acl entra como viewer (nao tem coluna role) e
nunca rebaixa um papel maior ja existente.
"""
import sqlite3, json, os, tempfile, time, hashlib, pwd, grp

SRC = os.environ.get('CLOUDIF_PORTAL_DB', '/var/lib/cloudif/portal/cloudif-portal.db')
DST = os.environ.get('CLOUDIF_CONTROL_DB', '/var/lib/cloudif/control-plane/control-plane.db')
VALID_ACL_ROLES = ('viewer', 'developer', 'maintainer', 'owner')
ROLE_RANK = {'viewer': 10, 'developer': 60, 'maintainer': 80, 'owner': 100}

os.makedirs(os.path.dirname(DST), exist_ok=True)
src = sqlite3.connect(f'file:{SRC}?mode=ro', uri=True, timeout=10); src.row_factory = sqlite3.Row
projects = {r['slug']: dict(r) for r in src.execute('select * from projects')}
ints = {r['project']: dict(r) for r in src.execute('select * from project_integrations')}
tenant_acl = {}
for r in src.execute("select tenant,subject_type,subject from tenant_acl"):
    tenant_acl.setdefault(r['tenant'], []).append({'type': r['subject_type'], 'subject': r['subject']})
project_acl = {}
for r in src.execute("select slug,subject_type,subject,role from project_acl"):
    role = str(r['role'] or 'viewer').strip().lower()
    if role not in VALID_ACL_ROLES:
        role = 'viewer'
    project_acl.setdefault(r['slug'], []).append({'type': r['subject_type'], 'subject': r['subject'], 'role': role})

fd, tmp = tempfile.mkstemp(prefix='control-plane-', suffix='.db', dir=os.path.dirname(DST)); os.close(fd)
try:
    db = sqlite3.connect(tmp)
    db.executescript('''
    pragma journal_mode=delete;
    create table registry_meta(key text primary key,value text not null);
    create table projects(project_id text primary key,slug text unique not null,name text,tenant text,owner text,status text,repo_url text,stack_id text,stack_name text,forgejo_status text,supabase_status text,komodo_status text,updated_at text);
    create table project_connectors(project_id text not null,connector text not null,enabled integer not null,status text,config_json text not null default '{}',primary key(project_id,connector));
    create table project_acl(project_id text not null,subject_type text not null,subject text not null,role text not null default 'viewer',primary key(project_id,subject_type,subject));
    ''')
    now = time.strftime('%Y-%m-%dT%H:%M:%SZ', time.gmtime())
    db.execute('insert into registry_meta values(?,?)', ('synced_at', now))
    for slug, p in projects.items():
        i = ints.get(slug, {})
        pid = 'prj_' + hashlib.sha256(slug.encode()).hexdigest()[:20]
        repo = i.get('forgejo_repo_url') or i.get('repo_url') or p.get('repo_url') or ''
        stack_id = i.get('komodo_stack_id') or i.get('stack_id') or ''
        stack_name = i.get('komodo_stack_name') or i.get('stack_name') or p.get('stack_name') or ''
        db.execute('insert into projects values(?,?,?,?,?,?,?,?,?,?,?,?,?)', (
            pid, slug, p.get('name') or slug, p.get('tenant') or p.get('tenant_default') or '', p.get('owner') or '',
            p.get('status') or 'unknown', repo, stack_id, stack_name,
            i.get('forgejo_status') or ('configured' if repo else 'missing'),
            i.get('supabase_status') or 'unknown',
            i.get('komodo_status') or p.get('komodo_status') or 'unknown', now))
        for connector, enabled, status in [('forgejo', bool(repo), i.get('forgejo_status') or ('configured' if repo else 'missing')),
                                            ('supabase', True, i.get('supabase_status') or 'unknown'),
                                            ('publication', bool(stack_id), i.get('komodo_status') or 'unknown'),
                                            ('ai', False, 'disabled')]:
            db.execute('insert into project_connectors values(?,?,?,?,?)', (pid, connector, 1 if enabled else 0, status, '{}'))
        owner = str(p.get('owner') or '').strip()
        merged = {}
        for a in list(project_acl.get(slug, [])) + list(tenant_acl.get(p.get('tenant') or '', [])):
            key = (a['type'], a['subject'])
            role = a.get('role', 'viewer')
            if owner and a['type'] == 'user' and a['subject'] == owner:
                role = 'owner'
            if key not in merged or ROLE_RANK.get(role, 0) > ROLE_RANK.get(merged[key], 0):
                merged[key] = role
        if owner:
            merged[('user', owner)] = 'owner'
        for (stype, subject), role in sorted(merged.items()):
            db.execute('insert into project_acl values(?,?,?,?)', (pid, stype, subject, role))
    db.commit(); assert db.execute('pragma integrity_check').fetchone()[0] == 'ok'; db.close()
    os.chmod(tmp, 0o640); os.replace(tmp, DST)
    try:
        os.chown(DST, pwd.getpwnam('cloudif-control').pw_uid, grp.getgrnam('cloudif-control').gr_gid)
    except KeyError:
        pass
finally:
    src.close()
    if os.path.exists(tmp):
        os.unlink(tmp)
print(json.dumps({'ok': True, 'projects': len(projects), 'destination': DST}))
