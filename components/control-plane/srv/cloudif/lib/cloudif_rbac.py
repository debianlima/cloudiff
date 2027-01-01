from __future__ import annotations
import os, sqlite3
from dataclasses import dataclass
from typing import Iterable

try:
    from cloudif_roles import ROLE_RANK, role_rank
except ModuleNotFoundError:  # carregamento por caminho absoluto, sem /srv/cloudif/lib no sys.path
    import sys
    sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
    from cloudif_roles import ROLE_RANK, role_rank

DB_PATH=os.environ.get('CLOUDIF_PORTAL_DB','/var/lib/cloudif/portal/cloudif-portal.db')
ADMIN_GROUPS={x.strip().lower() for x in os.environ.get('CLOUDIF_ADMIN_GROUPS','cloudif-tenants-admin,cloudif-admin').replace('|',',').split(',') if x.strip()}
ROLE_LEVEL=ROLE_RANK
ACTION_LEVEL={'project.view':10,'project.edit':60,'project.manage':80,'project.delete':100,'tenant.view':10,'tenant.manage':80,'tenant.delete':100,'admin.global':90}

def _groups(value)->set[str]:
    if isinstance(value,(list,tuple,set)): vals=value
    else: vals=str(value or '').replace('|',',').split(',')
    return {str(x).strip().lower() for x in vals if str(x).strip()}

def _identities(user)->set[str]:
    vals={str((user or {}).get(k) or '').strip().lower() for k in ('username','email','name')}
    return {x for x in vals if x}

def is_global_admin(user)->bool:
    return bool(_groups((user or {}).get('groups')) & ADMIN_GROUPS) or bool((user or {}).get('admin'))

def _level(role)->int:
    return role_rank(role)

def _project_level(con, user, slug)->int:
    ids=_identities(user); groups=_groups((user or {}).get('groups'))
    row=con.execute('select owner from projects where slug=?',(slug,)).fetchone()
    if row and str(row[0] or '').strip().lower() in ids: return ROLE_RANK['owner']
    level=0
    try:
        permissions=con.execute('select subject_type,subject_value,role from project_permissions where project=?',(slug,)).fetchall()
    except sqlite3.Error:
        permissions=[]
    for stype,subject,role in permissions:
        subject=str(subject or '').strip().lower()
        if (stype=='user' and subject in ids) or (stype=='group' and subject in groups): level=max(level,role_rank(role))
    try:
        acl_rows=con.execute('select subject_type,subject,role from project_acl where slug=?',(slug,)).fetchall()
    except sqlite3.OperationalError:
        acl_rows=[(stype,subject,'viewer') for stype,subject in con.execute('select subject_type,subject from project_acl where slug=?',(slug,)).fetchall()]
    for stype,subject,role in acl_rows:
        subject=str(subject or '').strip().lower()
        if (stype=='user' and subject in ids) or (stype=='group' and subject in groups): level=max(level,role_rank(role or 'viewer'))
    return level

def _tenant_level(con,user,tenant)->int:
    ids=_identities(user); groups=_groups((user or {}).get('groups')); level=0
    for stype,subject in con.execute('select subject_type,subject from tenant_acl where tenant=?',(tenant,)):
        subject=str(subject or '').strip().lower()
        if (stype=='user' and subject in ids) or (stype=='group' and subject in groups): level=max(level,ROLE_RANK['viewer'])
    return level

def authorize(user, action, *, project='', tenant='')->bool:
    if is_global_admin(user): return True
    need=ACTION_LEVEL.get(action,99)
    if action=='admin.global': return False
    with sqlite3.connect(DB_PATH) as con:
        level=_project_level(con,user,project) if action.startswith('project.') else _tenant_level(con,user,tenant)
    return level>=need

def explain(user, action, *, project='', tenant='')->dict:
    admin=is_global_admin(user)
    if admin: return {'allowed':True,'reason':'global_admin','level':ROLE_RANK['owner'],'required':ACTION_LEVEL.get(action,99)}
    with sqlite3.connect(DB_PATH) as con:
        level=_project_level(con,user,project) if action.startswith('project.') else _tenant_level(con,user,tenant)
    need=ACTION_LEVEL.get(action,99)
    return {'allowed':level>=need,'reason':'resource_role','level':level,'required':need}
