import glob
import html
import hashlib
import secrets
import json
import os
import shutil
import sqlite3
import subprocess
import threading
import time
import traceback
import uuid
import urllib.request
import urllib.error
from pathlib import Path

from cloudif_delete_git_komodo_action import forja_rollback

DB = Path('/var/lib/cloudif/portal/cloudif-portal.db')
ONBOARDING_DB = Path('/var/lib/cloudif/onboarding/onboarding.db')
AUDIT_ROOT = Path('/srv/cloudif/admin-project-deletions')
JOBS = Path('/srv/cloudif/jobs')
PROVISIONING = Path('/srv/cloudif/provisioning/projects')
AGENTS_DB = Path('/var/lib/cloudif/agents/agents.db')
NOTIFICATIONS_DB = Path('/var/lib/cloudif/notifications/notifications.db')
MONITOR_DB = Path('/var/lib/cloudif/monitoring/monitor.db')
ONBOARDING_SECRETS = Path('/var/lib/cloudif/onboarding/secrets')
JOB_ROOT = Path('/srv/cloudif/admin-project-deletions/.jobs')
WIZARD_ROOT = JOB_ROOT / '.wizard-tokens'


def issue_wizard_token(slug):
    WIZARD_ROOT.mkdir(parents=True, exist_ok=True)
    token=secrets.token_urlsafe(32)
    payload={'slug':slug,'created_at':time.time(),'expires_at':time.time()+900}
    target=WIZARD_ROOT/(hashlib.sha256(token.encode()).hexdigest()+'.json')
    target.write_text(json.dumps(payload,ensure_ascii=False,separators=(',',':')))
    os.chmod(target,0o600)
    return token


def consume_wizard_token(slug, token):
    if not token or any(ch.isspace() for ch in token): return False
    target=WIZARD_ROOT/(hashlib.sha256(token.encode()).hexdigest()+'.json')
    try:
        payload=json.loads(target.read_text())
    except Exception:
        return False
    try: target.unlink()
    except FileNotFoundError: pass
    return payload.get('slug')==slug and float(payload.get('expires_at') or 0)>=time.time()


def _confirmation_matches(slug, confirmation):
    import unicodedata
    expected = f'EXCLUIR {slug}'
    def normalize(value):
        text = unicodedata.normalize('NFKC', str(value or ''))
        text = ''.join(ch for ch in text if unicodedata.category(ch) != 'Cf')
        return ' '.join(text.split()).casefold()
    return normalize(confirmation) == normalize(expected)


def confirmation_matches(slug, confirmation):
    """Public preflight used by the HTTP controller before consuming wizard state."""
    return _confirmation_matches(slug, confirmation)


def _job_write(job_id, data):
    JOB_ROOT.mkdir(parents=True, exist_ok=True)
    target = JOB_ROOT / f'{job_id}.json'
    temporary = target.with_suffix('.tmp')
    temporary.write_text(json.dumps(data, ensure_ascii=False, indent=2) + '\n')
    os.replace(temporary, target)


def job_status(job_id):
    if not job_id or any(ch not in 'abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-' for ch in job_id):
        return {'ok': False, 'error': 'invalid_job_id'}
    path = JOB_ROOT / f'{job_id}.json'
    if not path.exists():
        return {'ok': False, 'error': 'job_not_found'}
    state=json.loads(path.read_text())
    if state.get('status')=='failed' and state.get('error')=='project_not_found':
        slug=str(state.get('slug') or '')
        previous={}
        for result_path in sorted(AUDIT_ROOT.glob(f'*-{slug}/result.json'),key=lambda x:x.stat().st_mtime,reverse=True):
            try:
                candidate=json.loads(result_path.read_text())
                if candidate.get('ok') is True: previous=candidate;break
            except Exception: pass
        if previous:
            state.update({'status':'succeeded','progress':100,'current_step':'Concluído','error':'','already_deleted':True,'result':{'ok':True,'already_deleted':True,'slug':slug,'tenant_preserved':previous.get('tenant_preserved') or '','message':'Projeto já excluído; resíduos verificados.'},'steps':[{'label':'Validação','status':'done','detail':'Projeto já excluído; resíduos verificados.'}]})
    return state


def start_job(slug, confirmation, actor):
    expected = f'EXCLUIR {slug}'
    if not _confirmation_matches(slug, confirmation):
        return {'ok': False, 'error': 'invalid_confirmation', 'expected': expected}
    JOB_ROOT.mkdir(parents=True, exist_ok=True)
    lock_path = JOB_ROOT / f'.{slug}.lock'
    lock_fd = None
    try:
        lock_fd = os.open(lock_path, os.O_CREAT | os.O_EXCL | os.O_WRONLY, 0o600)
        os.write(lock_fd, f'{os.getpid()} {time.time()}\n'.encode())
    except FileExistsError:
        for candidate in sorted(JOB_ROOT.glob('*.json'), key=lambda item: item.stat().st_mtime, reverse=True):
            try:
                existing = json.loads(candidate.read_text())
            except Exception:
                continue
            if existing.get('slug') == slug and existing.get('status') in {'queued', 'running'}:
                existing['deduplicated'] = True
                return existing
        try:
            if time.time() - lock_path.stat().st_mtime > 900:
                lock_path.unlink()
                return start_job(slug, confirmation, actor)
        except FileNotFoundError:
            return start_job(slug, confirmation, actor)
        return {'ok': False, 'error': 'project_delete_already_running', 'slug': slug}
    finally:
        if lock_fd is not None:
            os.close(lock_fd)

    job_id = uuid.uuid4().hex
    state = {
        'ok': True, 'job_id': job_id, 'slug': slug, 'actor': actor,
        'status': 'queued', 'current_step': 'Validação', 'progress': 0,
        'steps': [], 'started_at': time.strftime('%Y-%m-%dT%H:%M:%S%z'),
    }
    _job_write(job_id, state)

    def update(label, status='running', detail=''):
        current = job_status(job_id)
        steps = current.setdefault('steps', [])
        existing = next((item for item in steps if item.get('label') == label), None)
        if existing is None:
            existing = {'label': label}
            steps.append(existing)
        existing.update({'status': status, 'detail': detail, 'updated_at': time.strftime('%Y-%m-%dT%H:%M:%S%z')})
        current['current_step'] = label
        done = sum(1 for item in steps if item.get('status') in {'done', 'failed'})
        current['progress'] = min(95, done * 11)
        current['status'] = 'running'
        _job_write(job_id, current)

    def worker():
        try:
            result = execute(slug, confirmation, actor, progress=update)
            current = job_status(job_id)
            current.update({
                'status': 'succeeded' if result.get('ok') else 'failed',
                'progress': 100, 'result': result,
                'finished_at': time.strftime('%Y-%m-%dT%H:%M:%S%z'),
            })
            if not result.get('ok'):
                current['error'] = result.get('error') or 'delete_failed'
            _job_write(job_id, current)
        except Exception as exc:
            current = job_status(job_id)
            current.update({
                'status': 'failed', 'progress': 100,
                'error': type(exc).__name__, 'detail': str(exc)[:500],
                'traceback': traceback.format_exc(limit=8),
                'finished_at': time.strftime('%Y-%m-%dT%H:%M:%S%z'),
            })
            _job_write(job_id, current)
        finally:
            try:
                lock_path.unlink()
            except FileNotFoundError:
                pass

    threading.Thread(target=worker, name=f'project-delete-{job_id[:8]}', daemon=False).start()
    return state


def h(value):
    return html.escape(str(value if value is not None else ''), quote=True)


def _rows(db, table, key, slug):
    con = sqlite3.connect(db)
    con.row_factory = sqlite3.Row
    try:
        return [dict(row) for row in con.execute(f'SELECT * FROM {table} WHERE {key}=?', (slug,))]
    except sqlite3.DatabaseError:
        return []
    finally:
        con.close()


def project_owner(slug):
    slug=str(slug or '').strip()
    if not slug:
        return ''
    con=sqlite3.connect(DB)
    try:
        row=con.execute('SELECT owner FROM projects WHERE slug=?',(slug,)).fetchone()
        return str((row or [''])[0] or '').strip()
    finally:
        con.close()


def project_slugs_for_owner(username):
    username=str(username or '').strip().casefold()
    if not username:
        return set()
    con=sqlite3.connect(DB)
    try:
        return {
            str(row[0]) for row in con.execute(
                'SELECT slug FROM projects WHERE lower(trim(owner))=? ORDER BY slug',
                (username,),
            ).fetchall()
        }
    finally:
        con.close()


def can_delete_project(slug, username, global_admin=False):
    if global_admin:
        return True
    owner=project_owner(slug)
    return bool(owner and str(username or '').strip().casefold()==owner.casefold())


def can_read_job(job_id, username, global_admin=False):
    state=job_status(job_id)
    if not state.get('ok'):
        return False, state
    allowed=bool(global_admin or str(state.get('actor') or '').strip().casefold()==str(username or '').strip().casefold())
    return allowed, state


def projects():
    con = sqlite3.connect(DB)
    con.row_factory = sqlite3.Row
    try:
        return [dict(row) for row in con.execute(
            "SELECT slug,name,owner,tenant,repo_url,komodo_status,status FROM projects ORDER BY lower(name),slug"
        )]
    finally:
        con.close()


_DELETE_PREVIEW_FEEDBACK = """<div id="delete-preview-status" class="delete-preview-status" role="status" aria-live="polite" hidden><span class="delete-spinner" aria-hidden="true"></span><span>Gerando prévia… isso pode levar alguns segundos.</span></div>
<style id="delete-preview-css">
.delete-preview-status{display:flex;align-items:center;gap:10px;margin-top:12px;color:var(--cif-muted,#6b7280);font-size:.92rem}
.delete-preview-status[hidden]{display:none}
.delete-spinner{width:16px;height:16px;border:2px solid currentColor;border-right-color:transparent;border-radius:50%;display:inline-block;animation:delete-spin .8s linear infinite}
@keyframes delete-spin{to{transform:rotate(360deg)}}
.delete-preview-status button{margin-left:auto}
</style>
<script>
(function(){
  function wire(){
    var form=document.querySelector('form[action="/cloudiff/portal/"]');
    if(!form) return;
    var btn=form.querySelector('[data-delete-preview]');
    var st=document.getElementById('delete-preview-status');
    if(!btn||!st||btn.dataset.wired==='1') return;
    btn.dataset.wired='1';
    form.addEventListener('submit',function(){
      var sel=form.querySelector('select[name=slug]');
      if(sel && !sel.value) return;
      btn.disabled=true; btn.textContent='Gerando prévia…';
      st.hidden=false;
    });
  }
  if(document.readyState==='loading'){document.addEventListener('DOMContentLoaded',wire);}else{wire();}
})();
</script>"""

def preview(slug):
    project = _rows(DB, 'projects', 'slug', slug)
    if not project:
        previous={}
        for result_path in sorted(AUDIT_ROOT.glob(f'*-{slug}/result.json'),key=lambda x:x.stat().st_mtime,reverse=True):
            try:
                candidate=json.loads(result_path.read_text())
                if candidate.get('ok') is True: previous=candidate;break
            except Exception: pass
        if previous:
            return {'ok':True,'already_deleted':True,'slug':slug,'tenant_preserved':previous.get('tenant_preserved') or '','message':'Projeto já excluído; resíduos verificados.','finished_at':previous.get('finished_at') or ''}
        return {'ok': False, 'error': 'project_not_found', 'slug': slug}
    tenant = str(project[0].get('tenant') or '')
    local = {}
    con = sqlite3.connect(DB)
    try:
        for table, in con.execute("SELECT name FROM sqlite_master WHERE type='table' ORDER BY name"):
            cols = {row[1] for row in con.execute(f'PRAGMA table_info({table})')}
            key = next((candidate for candidate in ('slug', 'project_slug', 'project') if candidate in cols), None)
            if not key:
                continue
            count = con.execute(f'SELECT COUNT(*) FROM {table} WHERE {key}=?', (slug,)).fetchone()[0]
            if count:
                local[table] = count
    finally:
        con.close()
    remote = forja_rollback(slug, execute=False)
    return {
        'ok': True,
        'slug': slug,
        'project': project[0],
        'tenant_preserved': tenant,
        'local_rows': local,
        'jobs': sorted(glob.glob(str(JOBS / f'*{slug}*'))),
        'provisioning_path': str(PROVISIONING / slug) if (PROVISIONING / slug).exists() else '',
        'remote_preview': remote,
    }


def _delete_rows(con, slug):
    removed = {}
    tables = [row[0] for row in con.execute("SELECT name FROM sqlite_master WHERE type='table' ORDER BY name")]
    # Dependents first; projects last.
    preserved = {'project_public_ids'}
    tables = [t for t in tables if t not in preserved and t != 'projects'] + (['projects'] if 'projects' in tables else [])
    for table in tables:
        cols = {row[1] for row in con.execute(f'PRAGMA table_info({table})')}
        key = next((candidate for candidate in ('slug', 'project_slug', 'project') if candidate in cols), None)
        if not key:
            continue
        try:
            count = con.execute(f'DELETE FROM {table} WHERE {key}=?', (slug,)).rowcount
            if count:
                removed[table] = count
        except sqlite3.DatabaseError:
            continue
    return removed


def _env(path):
    data={}
    p=Path(path)
    if not p.exists(): return data
    for raw in p.read_text(errors='ignore').splitlines():
        line=raw.strip()
        if line and not line.startswith('#') and '=' in line:
            k,v=line.split('=',1);data[k.strip()]=v.strip().strip('"').strip("'")
    return data


def _post_json(url, token, payload, timeout=90, host=''):
    headers={'Accept':'application/json','Content-Type':'application/json'}
    if host: headers['Host']=host
    if token: headers.update({'X-CloudIF-Token':token,'Authorization':'Bearer '+token})
    req=urllib.request.Request(url,data=json.dumps(payload).encode(),headers=headers,method='POST')
    try:
        with urllib.request.urlopen(req,timeout=timeout) as response:
            return {'ok':200 <= response.status < 300,'status':response.status,'data':json.loads(response.read() or b'{}')}
    except urllib.error.HTTPError as exc:
        raw=exc.read().decode('utf-8','replace')
        try: data=json.loads(raw)
        except Exception: data={'raw':raw[:2000]}
        return {'ok':False,'status':exc.code,'error':'HTTPError','detail':str(exc)[:300],'data':data}
    except Exception as exc:
        return {'ok':False,'status':0,'error':type(exc).__name__,'detail':str(exc)[:300]}


def _destroy_runtime(slug, tenant, public_number=0):
    cfg=_env('/etc/cloudif/komodo-agent-client.env')
    return _post_json((cfg.get('KOMODO_AGENT_URL') or 'http://10.62.91.26:18098').rstrip('/')+'/komodo/stack/destroy',cfg.get('KOMODO_AGENT_TOKEN',''),{'project':slug,'tenant':tenant,'public_number':int(public_number or 0),'actor':'admin-project-delete'})


def _runtime_destroy_satisfied(result):
    if not isinstance(result,dict): return False
    if result.get('ok') is True: return True
    if int(result.get('status') or 0) != 422: return False
    data=result.get('data') if isinstance(result.get('data'),dict) else {}
    message=' '.join(str(data.get('message') or '').split()).casefold().rstrip('.')
    return message == 'projeto não integrado no komodo'.casefold()


def _remote_delete_satisfied(result):
    if not isinstance(result,dict): return False
    if result.get('ok') is True: return True
    data=result.get('data') if isinstance(result.get('data'),dict) else {}
    forgejo=data.get('forgejo') if isinstance(data.get('forgejo'),dict) else {}
    return forgejo.get('deleted') is True and int(forgejo.get('status') or 0) in {200,202,204}


def _accepted_result(result, reason):
    out=dict(result or {})
    if out.get('ok') is not True:
        out['upstream_ok']=False
        out['ok']=True
        out['accepted_idempotently']=reason
    return out


def _unpublish(public_number):
    if not public_number: return {'ok':True,'skipped':True}
    cfg=_env('/etc/cloudif/npm-publisher-client.env')
    return _post_json('http://10.62.91.25:18160/unpublish',cfg.get('NPM_PUBLISHER_TOKEN',''),{'public_number':int(public_number)},host='cloudif-publisher.internal')

def _backup_if_exists(source, destination):
    source=Path(source);destination=Path(destination)
    if not source.exists():
        return
    if source.suffix.lower() in {'.db','.sqlite','.sqlite3'}:
        source_connection=sqlite3.connect(f'file:{source}?mode=ro',uri=True,timeout=30)
        destination_connection=sqlite3.connect(destination,timeout=30)
        try:
            source_connection.execute('PRAGMA busy_timeout=30000')
            destination_connection.execute('PRAGMA busy_timeout=30000')
            source_connection.backup(destination_connection,pages=256,sleep=0.01)
            destination_connection.commit()
        finally:
            destination_connection.close()
            source_connection.close()
    else:
        shutil.copy2(source,destination)
    os.chmod(destination,0o600)


def _delete_agent_identity(slug):
    if not AGENTS_DB.exists(): return {'clients':0,'usage':0,'client_ids':[]}
    con=sqlite3.connect(AGENTS_DB)
    try:
        con.execute('BEGIN IMMEDIATE')
        rows=con.execute("SELECT client_id,project_slugs_json FROM clients WHERE client_id LIKE 'project-%'").fetchall()
        matches=[]
        for client_id,raw in rows:
            try: projects=json.loads(raw or '[]')
            except Exception: projects=[]
            if slug in projects: matches.append(client_id)
        usage=0
        for client_id in matches:
            usage += con.execute('DELETE FROM usage WHERE client_id=?',(client_id,)).rowcount
        clients=0
        for client_id in matches:
            clients += con.execute("DELETE FROM clients WHERE client_id=? AND client_id LIKE 'project-%'",(client_id,)).rowcount
        con.commit()
        return {'clients':clients,'usage':usage,'client_ids':matches}
    except Exception:
        con.rollback();raise
    finally: con.close()


def _delete_onboarding_state(slug):
    out={'project_onboarding':0,'onboarding_events':0,'credential_rotations':0,'secret_file':False}
    if ONBOARDING_DB.exists():
        con=sqlite3.connect(ONBOARDING_DB)
        try:
            con.execute('BEGIN IMMEDIATE')
            for table in ('credential_rotations','onboarding_events','project_onboarding'):
                cols={r[1] for r in con.execute(f'PRAGMA table_info({table})')}
                if 'project_slug' in cols:
                    out[table]=con.execute(f'DELETE FROM {table} WHERE project_slug=?',(slug,)).rowcount
            con.commit()
        except Exception:
            con.rollback();raise
        finally: con.close()
    secret=ONBOARDING_SECRETS/f'{slug}.json'
    if secret.exists():
        secret.unlink();out['secret_file']=True
    return out


BACKUP_STATE = Path('/var/lib/cloudif/portal/project-backup-settings.json')
BACKUP_ROOT = Path('/srv/cloudif/managed-backups/projects')


def _delete_backup_state(slug):
    out={'settings_removed':False,'files_removed':False}
    if BACKUP_STATE.exists():
        try:
            data=json.loads(BACKUP_STATE.read_text())
        except Exception:
            data={}
        projects=data.get('projects') or {}
        if slug in projects:
            projects.pop(slug,None);data['projects']=projects
            tmp=BACKUP_STATE.with_name(BACKUP_STATE.name+'.tmp')
            tmp.write_text(json.dumps(data,ensure_ascii=False,indent=2)+'\n');os.chmod(tmp,0o600);os.replace(tmp,BACKUP_STATE)
            out['settings_removed']=True
    root=BACKUP_ROOT/slug
    if root.exists():
        shutil.rmtree(root);out['files_removed']=True
    return out


def _delete_observability(slug):
    out={'notifications':0,'monitor_latest':0,'monitor_samples':0}
    if NOTIFICATIONS_DB.exists():
        con=sqlite3.connect(NOTIFICATIONS_DB)
        try:
            con.execute('BEGIN IMMEDIATE')
            out['notifications']=con.execute('DELETE FROM notifications WHERE project_slug=?',(slug,)).rowcount
            con.commit()
        except Exception:
            con.rollback();raise
        finally: con.close()
    if MONITOR_DB.exists():
        con=sqlite3.connect(MONITOR_DB)
        try:
            con.execute('BEGIN IMMEDIATE')
            out['monitor_latest']=con.execute('DELETE FROM latest WHERE slug=?',(slug,)).rowcount
            out['monitor_samples']=con.execute('DELETE FROM samples WHERE slug=?',(slug,)).rowcount
            con.commit()
        except Exception:
            con.rollback();raise
        finally: con.close()
    return out

def _latest_successful_delete(slug):
    candidates=sorted(AUDIT_ROOT.glob(f'*-{slug}/result.json'),key=lambda x:x.stat().st_mtime,reverse=True)
    for path in candidates:
        try:
            data=json.loads(path.read_text())
            if data.get('ok') is True: return data
        except Exception: pass
    return {}


def _recover_tenant(slug):
    previous=_latest_successful_delete(slug)
    tenant=str(previous.get('tenant_preserved') or '')
    if tenant: return tenant
    for path in sorted(JOBS.glob(f'*{slug}*.json'),key=lambda x:x.stat().st_mtime,reverse=True):
        try:
            data=json.loads(path.read_text());tenant=str(data.get('tenant') or '')
            if tenant:return tenant
        except Exception:pass
    return ''


def _cleanup_already_deleted(slug, actor, progress):
    tenant=_recover_tenant(slug)
    public_rows=_rows(DB,'project_public_ids','project_slug',slug)
    public_number=int(public_rows[0].get('public_number')) if public_rows else 0
    progress('Validação','done','Projeto já removido do Portal; verificando resíduos')
    progress('Publicação e aliases','running','Verificando aliases órfãos sem liberar o número público')
    publication=_unpublish(public_number)
    progress('Publicação e aliases','done' if publication.get('ok') else 'failed',f"HTTP {publication.get('status') or '-'}")
    progress('Stack e runtime','running','Verificando containers e stack órfãos')
    runtime=_destroy_runtime(slug,tenant,public_number)
    runtime_ok=_runtime_destroy_satisfied(runtime)
    progress('Stack e runtime','done' if runtime_ok else 'failed','Resíduos removidos ou já ausentes' if runtime_ok else 'Ainda há resíduos')
    if runtime_ok: runtime=_accepted_result(runtime,'komodo_project_not_integrated')
    remote=forja_rollback(slug,execute=True,include_komodo=False)
    remote_ok=_remote_delete_satisfied(remote)
    if remote_ok: remote=_accepted_result(remote,'forgejo_deleted_after_runtime_destroy')
    agent_identity=_delete_agent_identity(slug); onboarding_state=_delete_onboarding_state(slug); observability=_delete_observability(slug); backup_state=_delete_backup_state(slug)
    removed_paths=[]
    for candidate in glob.glob(str(JOBS / f'*{slug}*')):
        try: os.remove(candidate);removed_paths.append(candidate)
        except FileNotFoundError: pass
    provision_dir=PROVISIONING/slug
    if provision_dir.exists(): shutil.rmtree(provision_dir);removed_paths.append(str(provision_dir))
    ok=bool(publication.get('ok') and runtime_ok and remote_ok)
    result={'ok':ok,'already_deleted':True,'slug':slug,'actor':actor,'tenant_preserved':tenant,'public_number_reserved':public_number,'publication':publication,'runtime_destroy':runtime,'remote':remote,'agent_identity':agent_identity,'onboarding_state':onboarding_state,'observability':observability,'backup_state':backup_state,'removed_paths':removed_paths,'message':'Projeto já excluído; resíduos verificados e removidos.' if ok else 'Projeto já excluído do Portal, mas ainda há resíduos a verificar.','finished_at':time.strftime('%Y-%m-%dT%H:%M:%S%z')}
    if ok:_refresh_readmodel(slug,'project-deletion-reconciled')
    return result


def execute(slug, confirmation, actor, progress=None):
    progress = progress or (lambda *args, **kwargs: None)
    progress('Validação', 'running', 'Conferindo confirmação e projeto')
    expected = f'EXCLUIR {slug}'
    if not _confirmation_matches(slug, confirmation):
        return {'ok': False, 'error': 'invalid_confirmation', 'expected': expected}
    plan = preview(slug)
    if not plan.get('ok') and plan.get('error')=='project_not_found':
        return _cleanup_already_deleted(slug,actor,progress)
    progress('Validação', 'done' if plan.get('ok') else 'failed', 'Projeto localizado' if plan.get('ok') else 'Projeto não encontrado')
    if not plan.get('ok'):
        return plan
    public_rows=_rows(DB,'project_public_ids','project_slug',slug)
    public_number=int(public_rows[0].get('public_number')) if public_rows else 0
    stamp = time.strftime('%Y%m%d-%H%M%S')
    audit = AUDIT_ROOT / f'{stamp}-{time.time_ns() % 1000000000:09d}-{slug}'
    audit.mkdir(parents=True, exist_ok=False)
    _backup_if_exists(DB, audit / 'cloudif-portal.db')
    _backup_if_exists(ONBOARDING_DB, audit / 'onboarding.db')
    _backup_if_exists(AGENTS_DB, audit / 'agents.db')
    _backup_if_exists(NOTIFICATIONS_DB, audit / 'notifications.db')
    _backup_if_exists(MONITOR_DB, audit / 'monitor.db')
    secret_path=ONBOARDING_SECRETS/f'{slug}.json'
    if secret_path.exists(): _backup_if_exists(secret_path,audit/'onboarding-secret.json')
    (audit / 'preview.json').write_text(json.dumps(plan, ensure_ascii=False, indent=2) + '\n')

    progress('Publicação e aliases', 'running', 'Removendo publicação')
    publication = _unpublish(public_number)
    progress('Publicação e aliases', 'done' if publication.get('ok') else 'failed', f"HTTP {publication.get('status') or '-'}")
    if not publication.get('ok'):
        result={'ok':False,'error':'publication_delete_failed','publication':publication,'audit_dir':str(audit)}
        (audit/'result.json').write_text(json.dumps(result,ensure_ascii=False,indent=2)+'\n');return result
    progress('Stack e runtime', 'running', 'Removendo stack sem tocar no banco')
    runtime = _destroy_runtime(slug, plan.get('tenant_preserved') or '', public_number)
    runtime_ok = _runtime_destroy_satisfied(runtime)
    progress('Stack e runtime', 'done' if runtime_ok else 'failed', f"HTTP {runtime.get('status') or '-'}")
    if not runtime_ok:
        result={'ok':False,'error':'runtime_destroy_failed','runtime':runtime,'publication':publication,'audit_dir':str(audit)}
        (audit/'result.json').write_text(json.dumps(result,ensure_ascii=False,indent=2)+'\n');return result
    runtime = _accepted_result(runtime,'komodo_project_not_integrated')
    progress('Forgejo e agentes', 'running', 'Removendo repositório e estados dos agentes')
    remote = forja_rollback(slug, execute=True, include_komodo=False)
    remote_ok = _remote_delete_satisfied(remote)
    progress('Forgejo e agentes', 'done' if remote_ok else 'failed', f"HTTP {remote.get('status') or '-'}")
    if not remote_ok:
        result = {'ok': False, 'error': 'remote_delete_failed', 'remote': remote, 'audit_dir': str(audit)}
        (audit / 'result.json').write_text(json.dumps(result, ensure_ascii=False, indent=2) + '\n')
        return result
    remote = _accepted_result(remote,'forgejo_deleted_after_runtime_destroy')

    progress('Registros do Portal', 'running', 'Removendo vínculos e ACLs')
    con = sqlite3.connect(DB)
    try:
        con.execute('BEGIN IMMEDIATE')
        removed = _delete_rows(con, slug)
        con.commit()
    except Exception:
        con.rollback()
        raise
    finally:
        con.close()

    progress('Registros do Portal', 'done', f'{sum(removed.values()) if removed else 0} registro(s)')
    progress('Identidade e onboarding', 'running', 'Removendo identidade, onboarding e credenciais')
    agent_identity = _delete_agent_identity(slug)
    onboarding_state = _delete_onboarding_state(slug)
    onboarding_removed = onboarding_state.get('project_onboarding',0)
    observability = _delete_observability(slug)
    backup_state = _delete_backup_state(slug)
    progress('Identidade e onboarding', 'done', 'Estados e backup do projeto removidos')

    removed_paths = []
    for candidate in glob.glob(str(JOBS / f'*{slug}*')):
        try:
            os.remove(candidate)
            removed_paths.append(candidate)
        except FileNotFoundError:
            pass
    provision_dir = PROVISIONING / slug
    if provision_dir.exists():
        shutil.rmtree(provision_dir)
        removed_paths.append(str(provision_dir))

    progress('Reconciliação', 'running', 'Solicitando reconciliação em segundo plano')
    subprocess.Popen(['systemctl', 'start', '--no-block', 'cloudif-project-state-reconcile.service'], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, start_new_session=True)
    progress('Reconciliação', 'done', 'Solicitada sem bloquear a exclusão')
    result = {
        'ok': True,
        'slug': slug,
        'actor': actor,
        'tenant_preserved': plan.get('tenant_preserved') or '',
        'public_number_reserved': public_number,
        'publication': publication,
        'runtime_destroy': runtime,
        'remote': remote,
        'removed_rows': removed,
        'onboarding_removed': onboarding_removed,
        'agent_identity': agent_identity,
        'onboarding_state': onboarding_state,
        'observability': observability,
        'backup_state': backup_state,
        'removed_paths': removed_paths,
        'audit_dir': str(audit),
        'finished_at': time.strftime('%Y-%m-%dT%H:%M:%S%z'),
        'secrets_exposed': False,
    }
    (audit / 'result.json').write_text(json.dumps(result, ensure_ascii=False, indent=2) + '\n')
    _refresh_readmodel(slug,'project-deleted')
    return result


def _refresh_readmodel(slug,event='project-deleted'):
    try:
        import cloudif_portal_readmodel as readmodel
        readmodel.project_changed(slug,event,include_projects=True,include_connectors=True)
    except Exception:
        pass


def _stage(label, ok, detail=''):
    state='Concluído' if ok else 'Pendente ou falhou'
    cls='ok' if ok else 'bad'
    return f'<li><span class="pill {cls}">{h(state)}</span><strong>{h(label)}</strong><small>{h(detail)}</small></li>'


def _result_stages(result):
    if not result: return ''
    publication=result.get('publication') or {}
    runtime=result.get('runtime_destroy') or result.get('runtime') or {}
    remote=result.get('remote') or {}
    forge=((remote.get('data') or {}).get('forgejo') or {})
    removed=result.get('removed_rows') or {}
    items=[
        _stage('Publicação e aliases', publication.get('ok') is True, f"HTTP {publication.get('status') or '-'}"),
        _stage('Stack e repositório Komodo', runtime.get('ok') is True, f"HTTP {runtime.get('status') or '-'}"),
        _stage('Repositório Forgejo', forge.get('deleted') is True, f"HTTP {forge.get('status') or '-'}"),
        _stage('Registros do Portal', bool(removed) or result.get('ok') is True, f"{sum(removed.values()) if removed else 0} registros"),
        _stage('Identidade do agente', (result.get('agent_identity') or {}).get('clients',0) >= 0 and result.get('ok') is True, f"{(result.get('agent_identity') or {}).get('clients',0)} cliente(s)"),
        _stage('Onboarding e credencial', result.get('onboarding_removed',0) >= 0 and result.get('ok') is True, f"{result.get('onboarding_removed',0)} registro(s)"),
        _stage('Observabilidade', result.get('ok') is True, f"{sum((result.get('observability') or {}).values())} registro(s)"),
        _stage('Reconciliação', result.get('ok') is True, 'Solicitada após a exclusão'),
    ]
    return '<ol class="admin-delete-steps">'+''.join(items)+'</ol>'

def render(csrf_token, selected='', result=None, allowed_slugs=None):
    rows = projects()
    if allowed_slugs is not None:
        allowed_slugs={str(item) for item in allowed_slugs}
        rows=[row for row in rows if row.get('slug') in allowed_slugs]
        if selected and selected not in allowed_slugs:
            selected=''
    options = ''.join(
        f'<option value="{h(p["slug"])}"{" selected" if p["slug"] == selected else ""}>{h(p.get("name") or p["slug"])} — {h(p["slug"])}</option>'
        for p in rows
    )
    result_html = ''
    if result is not None:
        cls = 'ok' if result.get('ok') else 'bad'
        title = ('Projeto já excluído' if result.get('already_deleted') else 'Projeto excluído') if result.get('ok') else 'Exclusão não concluída'
        result_html = (
            f'<section class="card"><span class="pill {cls}">{h(title)}</span>'
            f'{_result_stages(result)}<details><summary>Relatório técnico</summary><pre style="white-space:pre-wrap;overflow:auto;max-height:420px">{h(json.dumps(result, ensure_ascii=False, indent=2))}</pre></details></section>'
        )
    selected_preview = preview(selected) if selected else None
    wizard_token = issue_wizard_token(selected) if selected_preview and selected_preview.get('ok') and not selected_preview.get('already_deleted') else ''
    preview_html = ''
    if selected_preview:
        if selected_preview.get('already_deleted'):
            preview_html = f'<section class="card"><span class="pill ok">Projeto já excluído</span><p>{h(selected_preview.get("message"))}</p><p class="small">Tenant preservado: <strong>{h(selected_preview.get("tenant_preserved") or "não informado")}</strong></p></section>'
        else:
            project = selected_preview.get('project') or {}
            local_rows = selected_preview.get('local_rows') or {}
            local_count = sum(int(value or 0) for value in local_rows.values())
            preview_html = f'''<section class="project-delete-preview">
  <div class="project-delete-preview__head"><div><span class="project-delete-kicker">Prévia</span><h2>{h(project.get('name') or selected)}</h2><p><code>{h(selected)}</code></p></div><span class="pill bad">Exclusão definitiva</span></div>
  <dl class="project-delete-impact"><div><dt>Banco / tenant</dt><dd>{h(selected_preview.get('tenant_preserved') or 'Nenhum vinculado')} <small>será preservado</small></dd></div><div><dt>Registros locais</dt><dd>{local_count}</dd></div><div><dt>Jobs vinculados</dt><dd>{len(selected_preview.get('jobs') or [])}</dd></div><div><dt>Repositório / runtime</dt><dd>serão removidos</dd></div></dl>
  <p class="project-delete-warning">Revise o projeto acima. A aplicação, publicações, repositório e estados operacionais serão removidos; o banco permanece.</p>
  <details class="project-delete-technical"><summary>Ver detalhes técnicos da prévia</summary><pre>{h(json.dumps(selected_preview, ensure_ascii=False, indent=2))}</pre></details>
</section>'''
    form_html = ''
    if selected_preview and selected_preview.get('ok') and not selected_preview.get('already_deleted'):
        form_html = f'''<form id="admin-delete-form" method="post" action="/cloudiff/portal/action/admin-delete-project" data-delete-confirmation="EXCLUIR {h(selected)}">
    <input type="hidden" name="csrf_token" value="{h(csrf_token)}">
    <input type="hidden" name="slug" value="{h(selected)}">
    <input type="hidden" name="wizard_token" value="{h(wizard_token)}">
    <label>Digite exatamente <code>EXCLUIR {h(selected)}</code><input name="confirm_text" required autocomplete="off" data-project-delete-confirm></label>
    <p class="small" data-project-delete-confirm-status>Digite exatamente <code>EXCLUIR {h(selected)}</code> para habilitar a exclusão.</p>
    <button class="btn danger" type="submit" data-project-delete-submit disabled>Excluir projeto definitivamente</button>
  </form>'''
    return f'''
<section class="card admin-delete-project">
  <div class="section-title"><div><h1>Excluir projeto</h1><p>Remoção administrativa de Portal, Forgejo, Komodo, onboarding, jobs e artefatos. O tenant/banco é preservado.</p></div><span class="pill bad">Ação irreversível</span></div>
  <form method="get" action="/cloudiff/portal/">
    <input type="hidden" name="tab" value="admin-excluir-projeto">
    <label>Projeto<select name="slug" required><option value="">Selecione</option>{options}</select></label>
    <button class="btn light" type="submit" data-delete-preview>Gerar prévia</button>
  </form>
  {_DELETE_PREVIEW_FEEDBACK}
  {preview_html}
  {form_html}
</section>{result_html}
<div id="project-delete-modal" class="project-delete-modal" hidden aria-hidden="true">
  <div class="project-delete-backdrop"></div>
  <section class="project-delete-dialog" role="dialog" aria-modal="true" aria-labelledby="project-delete-title" aria-describedby="project-delete-subtitle" tabindex="-1">
    <header><div><span class="project-delete-kicker">Exclusão definitiva</span><h2 id="project-delete-title">Preparando exclusão</h2><p id="project-delete-subtitle">O tenant e o banco serão preservados.</p></div><button type="button" class="btn light" data-project-delete-close>Fechar</button></header>
    <div id="project-delete-modal-body" class="project-delete-modal-body"></div>
    <footer id="project-delete-modal-footer"></footer>
  </section>
</div>
<style>
body.project-delete-modal-open{{overflow:hidden}}
.project-delete-modal{{position:fixed;inset:0;z-index:10000;display:grid;place-items:center;padding:24px;color:var(--ink,#0f1f14)}}
.project-delete-modal[hidden]{{display:none}}
.project-delete-backdrop{{position:absolute;inset:0;background:var(--overlay,rgba(15,23,42,.62));backdrop-filter:blur(2px)}}
.project-delete-dialog{{position:relative;z-index:1;display:grid;grid-template-rows:auto minmax(0,1fr) auto;width:min(900px,100%);max-height:88vh;overflow:hidden;border:1px solid var(--rule,#dce3da);border-radius:18px;background:var(--surface,#fff);color:var(--ink,#0f1f14);box-shadow:0 28px 90px var(--overlay,rgba(15,23,42,.35))}}
.project-delete-dialog>header{{display:flex;align-items:flex-start;justify-content:space-between;gap:18px;padding:22px 24px;border-bottom:1px solid var(--rule,#dce3da);background:var(--paper,#f6f7f3)}}
.project-delete-dialog h2{{margin:4px 0;color:var(--ink,#0f1f14)}}
.project-delete-dialog header p{{margin:0;color:var(--ink-2,#42544a)}}
.project-delete-kicker{{font-size:.72rem;font-weight:850;letter-spacing:.08em;text-transform:uppercase;color:var(--iff-dark,#0b6418)}}
.project-delete-modal-body{{display:grid;gap:16px;padding:22px 24px;overflow:auto;background:var(--surface,#fff);color:var(--ink,#0f1f14)}}
.project-delete-dialog>footer{{display:flex;justify-content:flex-end;gap:10px;padding:16px 24px;border-top:1px solid var(--rule,#dce3da);background:var(--surface,#fff)}}
.project-delete-live{{display:flex;gap:10px;align-items:center;padding:12px;border:1px solid var(--rule,#dce3da);border-radius:11px;background:var(--rule-soft,#edf1eb);color:var(--ink,#0f1f14)}}
.project-delete-live small{{display:block;color:var(--ink-2,#42544a)}}
.project-delete-progress-wrap{{display:grid;gap:7px;color:var(--ink-2,#42544a)}}
.project-delete-progress-wrap progress{{width:100%;height:12px;accent-color:var(--focus,#1b5fbf)}}
.project-delete-timeline{{display:grid;gap:9px;margin:0;padding:0;list-style:none}}
.project-delete-step{{display:grid;grid-template-columns:26px 1fr auto;gap:12px;align-items:center;padding:12px;border:1px solid var(--rule,#dce3da);border-radius:11px;background:var(--surface,#fff);color:var(--ink,#0f1f14)}}
.project-delete-step.pending{{opacity:.72}}
.project-delete-step.running{{background:var(--rule-soft,#edf1eb);border-color:var(--focus,#1b5fbf)}}
.project-delete-step.done{{background:var(--iff-wash,#eaf4ec);border-color:var(--iff,#168821)}}
.project-delete-step.failed{{background:var(--halt-wash,#faebec);border-color:var(--halt,#9c1c24)}}
.project-delete-step-icon{{width:24px;height:24px;display:grid;place-items:center;border-radius:999px;background:var(--rule-soft,#edf1eb);color:var(--ink,#0f1f14);font-size:.72rem;font-weight:900}}
.project-delete-step.running .project-delete-step-icon{{background:var(--focus,#1b5fbf);color:var(--surface,#fff)}}
.project-delete-step.done .project-delete-step-icon{{background:var(--iff,#168821);color:var(--on-iff,#fff)}}
.project-delete-step.failed .project-delete-step-icon{{background:var(--halt,#9c1c24);color:var(--surface,#fff)}}
.project-delete-step small{{display:block;color:var(--ink-2,#42544a);margin-top:2px}}
.project-delete-dots{{display:inline-flex;gap:4px;align-items:center}}
.project-delete-dots i{{width:5px;height:5px;border-radius:999px;background:currentColor;animation:project-delete-pulse 1.1s infinite ease-in-out}}
.project-delete-dots i:nth-child(2){{animation-delay:.18s}}
.project-delete-dots i:nth-child(3){{animation-delay:.36s}}
@keyframes project-delete-pulse{{0%,80%,100%{{opacity:.25;transform:translateY(0)}}40%{{opacity:1;transform:translateY(-3px)}}}}
.project-delete-terminal{{padding:14px;border-radius:11px;color:var(--ink,#0f1f14)}}
.project-delete-terminal.ok{{background:var(--iff-wash,#eaf4ec);border:1px solid var(--iff,#168821)}}
.project-delete-terminal.bad{{background:var(--halt-wash,#faebec);border:1px solid var(--halt,#9c1c24)}}
@media(max-width:700px){{.project-delete-modal{{padding:0}}.project-delete-dialog{{width:100%;height:100%;max-height:none;border-radius:0}}.project-delete-step{{grid-template-columns:26px 1fr}}.project-delete-step>.pill{{grid-column:2;justify-self:start}}}}
</style>
<script>
(() => {{
 const form=document.getElementById('admin-delete-form');if(!form)return;
 const modal=document.getElementById('project-delete-modal'),dialog=modal.querySelector('.project-delete-dialog'),closeButtons=[...modal.querySelectorAll('[data-project-delete-close]')],body=document.getElementById('project-delete-modal-body'),footer=document.getElementById('project-delete-modal-footer'),title=document.getElementById('project-delete-title'),subtitle=document.getElementById('project-delete-subtitle'),button=form.querySelector('button[type=submit]'),confirmInput=form.querySelector('[data-project-delete-confirm]'),confirmStatus=form.querySelector('[data-project-delete-confirm-status]'),expectedConfirmation=String(form.dataset.deleteConfirmation||'');
 const labels=['Validação','Publicação e aliases','Stack e runtime','Forgejo e agentes','Registros do Portal','Identidade e onboarding','Reconciliação'];
 const esc=v=>String(v??'').replace(/[&<>"']/g,c=>({{'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;',"'":'&#39;'}}[c]));
 const normalizeConfirmation=v=>String(v??'').normalize('NFKC').replace(/\\p{{Cf}}/gu,'').trim().replace(/\\s+/g,' ').toLocaleLowerCase();
 function syncConfirmation(){{const ok=normalizeConfirmation(confirmInput?.value)===normalizeConfirmation(expectedConfirmation);button.disabled=!ok;if(confirmStatus){{confirmStatus.textContent=ok?'Confirmação reconhecida.':'Digite exatamente '+expectedConfirmation+' para habilitar a exclusão.';confirmStatus.dataset.valid=ok?'1':'0'}}return ok}}
 confirmInput?.addEventListener('input',syncConfirmation);syncConfirmation();
 const errorText=(code,expected='')=>{{const key=String(code||'');const labels={{invalid_confirmation:'A confirmação não confere. Digite exatamente '+(expected||'EXCLUIR <projeto>')+'.',wizard_required:'A prévia de exclusão expirou. Gere uma nova prévia e confirme novamente.',invalid_csrf:'Sua sessão mudou. Atualize a página e tente novamente.'}};return labels[key]||key||'Não foi possível iniciar a exclusão.'}};
 let activeJob='',terminal=false,lastJob=null,opener=null;
 const dots=()=>'<span class="project-delete-dots" aria-label="Executando"><i></i><i></i><i></i></span>';
 function setClosable(value){{closeButtons.forEach(x=>{{x.disabled=!value;x.setAttribute('aria-disabled',String(!value))}})}}
 function openModal(){{opener=document.activeElement;setClosable(false);modal.hidden=false;modal.setAttribute('aria-hidden','false');document.body.classList.add('project-delete-modal-open');setTimeout(()=>dialog.focus(),0)}}
 function closeModal(){{if(!terminal)return;modal.hidden=true;modal.setAttribute('aria-hidden','true');document.body.classList.remove('project-delete-modal-open');const target=opener;opener=null;if(target&&document.contains(target))target.focus()}}
 closeButtons.forEach(x=>x.onclick=closeModal);
 modal.querySelector('.project-delete-backdrop').onclick=closeModal;
 document.addEventListener('keydown',e=>{{if(e.key==='Escape')closeModal()}});
 function timeline(job={{}}){{const known=new Map((job.steps||[]).map(x=>[x.label,x]));return labels.map((label,index)=>{{const item=known.get(label)||{{status:'pending',detail:'Aguardando etapa anterior.'}},status=item.status||'pending',icon=status==='done'?'✓':status==='failed'?'!':status==='running'?dots():String(index+1),badge=status==='done'?'Concluído':status==='failed'?'Falhou':status==='running'?'Executando':'Aguardando';return `<li class="project-delete-step ${{status}}"><span class="project-delete-step-icon">${{icon}}</span><div><strong>${{esc(label)}}</strong><small>${{esc(item.detail||'')}}</small></div><span class="pill ${{status==='done'?'ok':status==='failed'?'bad':'muted'}}">${{badge}}</span></li>`}}).join('')}}
 function preparing(){{title.textContent='Exclusão iniciada';subtitle.textContent='Criando o job e preservando o tenant.';body.innerHTML=`<div class="project-delete-live">${{dots()}}<div><strong>Preparando exclusão</strong><small>Não feche esta janela.</small></div></div><div class="project-delete-progress-wrap"><progress max="100" value="2"></progress><small>O servidor está preparando a operação.</small></div><ol class="project-delete-timeline">${{timeline({{steps:[{{label:'Validação',status:'running',detail:'Conferindo projeto e confirmação'}}]}})}}</ol>`;footer.innerHTML='<button class="btn light" type="button" disabled>Aguarde…</button>'}}
 function drawJob(job){{lastJob=job;activeJob=['queued','running'].includes(job.status)?job.job_id||activeJob:'';terminal=!activeJob;setClosable(terminal);const progress=Number(job.progress||0),failed=job.status==='failed',done=job.status==='succeeded';title.textContent=done?'Projeto removido':failed?'A exclusão falhou':'Exclusão em andamento';subtitle.textContent=done?'Projeto removido e tenant preservado.':failed?'O processo foi interrompido com segurança.':job.current_step||'Preparando próxima etapa.';const live=!failed&&!done?`<div class="project-delete-live">${{dots()}}<div><strong>${{esc(job.current_step||'Executando')}}</strong><small>O servidor continua trabalhando. Não feche esta janela.</small></div></div>`:'';const terminalBox=done?'<div class="project-delete-terminal ok"><strong>Exclusão concluída.</strong><p>O projeto foi removido e o tenant foi preservado.</p></div>':failed?`<div class="project-delete-terminal bad"><strong>Não foi possível concluir.</strong><p>${{esc(job.error||job.detail||job.result?.error||'Falha não identificada.')}}</p></div>`:'';body.innerHTML=`${{live}}<div class="project-delete-progress-wrap"><progress max="100" value="${{progress}}"></progress><small>${{progress}}% concluído</small></div><ol class="project-delete-timeline">${{timeline(job)}}</ol>${{terminalBox}}`;footer.innerHTML=terminal?'<button class="btn" type="button" data-project-finish>Fechar e atualizar</button>':'<button class="btn light" type="button" disabled>Exclusão em andamento…</button>';footer.querySelector('[data-project-finish]')?.addEventListener('click',()=>location.reload())}}
 function showReconnect(attempt){{title.textContent='Confirmando conclusão';subtitle.textContent='Recuperando o resultado final do processo…';const banner=`<div class="project-delete-live" data-project-reconnect>${{dots()}}<div><strong>Reconectando ao processo</strong><small>Tentativa ${{attempt+1}} de 75. As etapas concluídas foram preservadas.</small></div></div>`;const previous=body.querySelector('[data-project-reconnect]');if(previous)previous.outerHTML=banner;else body.insertAdjacentHTML('afterbegin',banner);footer.innerHTML='<button class="btn light" type="button" disabled>Confirmando resultado…</button>'}}
 async function poll(id,attempt=0){{id=String(id||'').trim();if(!id||id==='undefined'){{activeJob='';terminal=true;return drawJob({{status:'failed',progress:100,error:'Identificador da exclusão ausente.',steps:[{{label:'Validação',status:'failed',detail:'O servidor não retornou o job.'}}]}})}}try{{const response=await fetch(`/cloudiff/portal/api/admin-delete-project-status?job_id=${{encodeURIComponent(id)}}`,{{headers:{{Accept:'application/json','Cache-Control':'no-store'}},credentials:'same-origin'}});const type=(response.headers.get('content-type')||'').toLowerCase(),text=await response.text();if(!type.includes('application/json')){{const error=new Error(`Resposta inválida do servidor (HTTP ${{response.status}})`);error.status=response.status;throw error}}const job=JSON.parse(text);if(!response.ok){{const error=new Error(job.error||`HTTP ${{response.status}}`);error.status=response.status;throw error}}drawJob(job);if(['queued','running'].includes(job.status))setTimeout(()=>poll(id,0),1000)}}catch(error){{const transient=[0,404,408,425,429,500,502,503,504].includes(Number(error.status||0));if(transient&&attempt<75){{showReconnect(attempt);setTimeout(()=>poll(id,attempt+1),1200);return}}activeJob='';terminal=true;if(lastJob){{drawJob(lastJob);title.textContent='Resultado ainda não confirmado';subtitle.textContent='A operação pode ter terminado no servidor.';body.insertAdjacentHTML('beforeend',`<div class="project-delete-terminal bad"><strong>Não foi possível confirmar o resultado.</strong><p>${{esc(error.message)}}</p></div>`);footer.innerHTML='<button class="btn" type="button" data-project-finish>Fechar e atualizar</button>';footer.querySelector('[data-project-finish]').onclick=()=>location.reload();return}}drawJob({{status:'failed',progress:0,error:error.message,steps:[{{label:'Validação',status:'failed',detail:error.message}}]}})}}}}
 form.addEventListener('submit',async event=>{{event.preventDefault();if(form.dataset.deleteSubmitting==='1')return;if(!syncConfirmation())return;if(!confirm('Confirma a exclusão definitiva? O banco será preservado.'))return;form.dataset.deleteSubmitting='1';button.disabled=true;button.textContent='Iniciando…';activeJob='';terminal=false;openModal();preparing();const formData=new FormData(form);formData.set('async','1');const csrf=String(formData.get('csrf_token')||''),data=new URLSearchParams();for(const [key,value] of formData.entries())data.append(key,String(value));try{{const response=await fetch(form.action,{{method:'POST',body:data,credentials:'same-origin',headers:{{Accept:'application/json','Content-Type':'application/x-www-form-urlencoded;charset=UTF-8','X-CSRF-Token':csrf}}}}),type=(response.headers.get('content-type')||'').toLowerCase(),text=await response.text();let payload;try{{payload=type.includes('application/json')?JSON.parse(text):{{error:text.replace(/<[^>]+>/g,' ').replace(/\\s+/g,' ').trim().slice(0,240)||`HTTP ${{response.status}}`}}}}catch(_e){{payload={{error:`Resposta inválida do servidor (HTTP ${{response.status}})`}}}}const job=payload&&payload.result&&typeof payload.result==='object'?payload.result:payload;if(!response.ok)throw new Error(errorText(job.error||job.detail||payload.error,job.expected||payload.expected||''));const jobId=String(job.job_id||payload.job_id||'').trim();if(!jobId||jobId==='undefined')throw new Error('O servidor não retornou o identificador da exclusão.');activeJob=jobId;drawJob({{...job,job_id:jobId}});poll(jobId)}}catch(error){{form.dataset.deleteSubmitting='';activeJob='';terminal=true;drawJob({{status:'failed',progress:100,error:error.message,steps:[{{label:'Validação',status:'failed',detail:error.message}}]}});button.textContent='Tentar novamente';syncConfirmation()}}}});
}})();
</script>
'''
