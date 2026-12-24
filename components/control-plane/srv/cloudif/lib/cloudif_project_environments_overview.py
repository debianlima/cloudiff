#!/usr/bin/env python3
from __future__ import annotations

import json
import sqlite3
import time
from pathlib import Path
from typing import Any

from cloudif_project_environment_web import authorization, handle_get as environment_get
from cloudif_project_runtime_reconcile_web import handle_get as runtime_get

PORTAL_DB=Path('/var/lib/cloudif/portal/cloudif-portal.db')
PREVIEW_DB=Path('/var/lib/cloudif/preview-broker/previews.sqlite3')
ENVIRONMENTS=('preview','homologation','production')


def _config(slug:str,environment:str,username:str,groups:list[str]|set[str])->dict[str,Any]:
    try:
        code,data=environment_get(slug,'effective',{'environment':environment},username,groups)
        if code==200 and data.get('ok'):
            missing=data.get('missingRequired') or []
            return {
                'revision':int(data.get('environmentRevision') or 0),
                'configurationRevision':int(data.get('configurationRevision') or 0),
                'digest':str(data.get('environmentDigest') or ''),
                'valid':bool(data.get('valid')),
                'missingRequired':len(missing),
            }
    except Exception:
        pass
    return {'revision':0,'configurationRevision':0,'digest':'','valid':False,'missingRequired':0}


def _runtime(slug:str,environment:str,username:str,groups:list[str]|set[str])->dict[str,Any]:
    if environment not in {'homologation','production'}:return {}
    try:
        code,data=runtime_get(slug,'status',{'environment':environment},username,groups)
        states=data.get('states') or [] if code==200 and isinstance(data,dict) else []
        if states:
            state=dict(states[0])
            return {
                'status':str(state.get('status') or 'unknown'),
                'deploymentId':str(state.get('deploymentId') or ''),
                'buildJobId':str(state.get('buildJobId') or ''),
                'configRevision':int(state.get('configRevision') or 0),
                'environmentDigest':str(state.get('environmentDigest') or ''),
                'updatedAt':int(state.get('updatedAt') or 0),
            }
    except Exception:
        pass
    return {}


def _sgrep_w1_live_http()->tuple[bool,str]:
    # TLS-verifies the public W1 URL and obtains the *running* image commit,
    # independently from Git checkout and the original adoption record.
    import re
    import urllib.error
    import urllib.request
    target='https://1026-w1-preview.cloudiff.duckdns.org/health'
    try:
        request=urllib.request.Request(target,headers={'Cache-Control':'no-cache'},method='GET')
        with urllib.request.urlopen(request,timeout=6) as response:
            if response.status!=200 or response.geturl()!=target:return False,''
            body=json.loads(response.read(800).decode('utf-8','replace'))
            if not isinstance(body,dict) or body.get('ok') is not True or body.get('service')!='sgrep-web':
                return False,''
            sha=str(response.headers.get('X-CloudIFF-Source-Commit') or '').strip()
            if not re.fullmatch(r'[a-f0-9]{40}',sha):sha=''
            return True,sha
    except (urllib.error.URLError,ValueError,OSError,TimeoutError):
        return False,''


def _linked_sgrep_source_preview(slug:str)->dict[str,Any]:
    # Read-only adopted Preview W1; no synthetic CloudIFF broker deployment.
    if slug!='sgrep-v2' or not PORTAL_DB.exists():return {}
    try:
        with sqlite3.connect(f'file:{PORTAL_DB}?mode=ro',uri=True,timeout=10) as con:
            sql="""
                SELECT stage_code,status,url,source_repo,source_commit,source_checkout,
                       app_container,gateway_container,data_isolated,source_bind_readonly,
                       https_via_internal_proxy_verified
                  FROM project_preview_source_links
                 WHERE project_slug=?"""
            try:
                row=con.execute(sql+' AND coalesce(slot,1)=1',(slug,)).fetchone()
            except sqlite3.OperationalError:  # tabela legada sem a coluna slot (ADR-001 v2)
                row=con.execute(sql,(slug,)).fetchone()
        if not row:return {}
        stage,state,url,repo,commit,checkout,app,bridge,db_isolated,source_ro,https_ok=row
        if (stage!='W1' or state!='online'
            or url!='https://1026-w1-preview.cloudiff.duckdns.org/'
            or repo!='cloudif-sgrep-v2/sgrep_v2'
            or checkout!='/srv/cloudif/sgrep-v2/preview/source'
            or app!='cloudif-sgrep-v2-preview-app'
            or bridge!='cloudif-p1026-w1-preview-web'
            or int(db_isolated)!=1 or int(source_ro)!=1 or int(https_ok)!=1
            or len(commit)!=40 or any(c not in '0123456789abcdef' for c in commit)):
            return {}
        healthy,live_commit=_sgrep_w1_live_http()
        return {'status':'active' if healthy else 'attention',
                'previewId':'W1','buildJobId':'',
                'commit':live_commit or commit,'createdAt':0,'expiresAt':0,'url':url,
                'liveHealthVerified':healthy,
                'linkMode':'forgejo_source_preview_w1',
                'runtimeContainer':app,'bridgeContainer':bridge,
                'sourceMode':'commit_pinned_optimized_build',
                'managedByCloudiffPreviewFlow':False}
    except (sqlite3.Error,OSError,TypeError,ValueError):
        return {}



def _linked_integration_identity(slug:str)->dict[str,Any]:
    if not PORTAL_DB.exists():return {}
    try:
        with sqlite3.connect(f'file:{PORTAL_DB}?mode=ro',uri=True,timeout=10) as con:
            con.row_factory=sqlite3.Row
            row=con.execute("select komodo_repo_id,komodo_stack_id,komodo_repo_name,komodo_stack_name from project_integrations where project=?",(slug,)).fetchone()
            public=con.execute("select public_number from project_public_ids where project_slug=?",(slug,)).fetchone()
        if not row or not public:return {}
        expected='cloudif-'+slug
        if str(row['komodo_repo_name'] or '')!=expected or str(row['komodo_stack_name'] or '')!=expected:return {}
        repo=str(row['komodo_repo_id'] or '');stack=str(row['komodo_stack_id'] or '')
        if len(repo)!=24 or len(stack)!=24:return {}
        return {'publicNumber':int(public['public_number']),'repoId':repo,'stackId':stack}
    except Exception:return {}


def _fixed_preview_generation(slug:str)->int:
    if not PORTAL_DB.exists():return 1
    try:
        with sqlite3.connect(f'file:{PORTAL_DB}?mode=ro',uri=True,timeout=10) as con:
            row=con.execute("select coalesce(max(preview_generation),0) from publication_candidates where project_slug=? and preview_generation>0",(slug,)).fetchone()
        generation=int(row[0] or 0) if row else 0
        return generation if generation>0 else 1
    except Exception:return 1


def _has_canonical_slot(slug:str)->bool:
    if not PORTAL_DB.exists():return False
    try:
        with sqlite3.connect(f'file:{PORTAL_DB}?mode=ro',uri=True,timeout=10) as con:
            row=con.execute("select 1 from project_preview_slots where project_slug=? and kind='canonical' limit 1",(slug,)).fetchone()
        return bool(row)
    except Exception:return False


def _official_preview(slug:str,username:str,groups:list[str]|set[str])->dict[str,Any]:
    linked=_linked_integration_identity(slug)
    try:
        import cloudif_portal_publications as publications
        lower={str(x).strip().lower() for x in groups}
        user={'username':username,'email':'','groups':list(groups),'admin':'cloudif-tenants-admin' in lower,'professor':'cloudif-professor' in lower}
        data=publications.preview_status(slug,user)
        if data.get('ok') is True and data.get('configured') is True:
            kind=str(data.get('runtimeKind') or '')
            return {
                'status':'active' if data.get('healthy') else 'attention',
                'previewId':str(data.get('stageCode') or 'W1'),'buildJobId':'',
                'commit':str(((data.get('git') or {}).get('head')) or ''),
                'createdAt':0,'expiresAt':0,'url':str(data.get('url') or ''),
                'linkMode':'forgejo_source_preview_wn' if kind=='linked-compose' else kind,
                'runtimeContainer':str(data.get('container') or ''),'bridgeContainer':str(data.get('bridge') or ''),
                'sourceMode':str(data.get('sourceMode') or ''),'managedByCloudiffPreviewFlow':True,
            }
        if data.get('ok') is True and data.get('configured') is False:
            status_text=str(data.get('status') or data.get('reason') or 'sem imagem/source')
            return {
                'status':status_text,'previewId':'','buildJobId':'','commit':'',
                'createdAt':0,'expiresAt':0,'url':'','linkMode':'','runtimeContainer':'','bridgeContainer':'',
                'sourceMode':'','imageAvailable':bool(data.get('imageAvailable')),
                'sourceAvailable':bool(data.get('sourceAvailable')),'materialized':False,
                'managedByCloudiffPreviewFlow':True,
            }
    except Exception:
        if linked and _has_canonical_slot(slug):
            number=int(linked['publicNumber']);generation=_fixed_preview_generation(slug)
            return {'status':'attention','previewId':'W'+str(generation),'buildJobId':'','commit':'','createdAt':0,'expiresAt':0,
                    'url':f'https://{number}-w{generation}-preview.cloudiff.duckdns.org/','linkMode':'forgejo_source_preview_wn',
                    'runtimeContainer':'','bridgeContainer':f'cloudif-p{number}-w{generation}-preview-web','sourceMode':'forgejo-linked-stack',
                    'managedByCloudiffPreviewFlow':True}
    return _preview(slug)


def _preview(slug:str)->dict[str,Any]:
    if not PREVIEW_DB.exists():return _linked_sgrep_source_preview(slug)
    try:
        con=sqlite3.connect(f'file:{PREVIEW_DB}?mode=ro',uri=True,timeout=10);con.row_factory=sqlite3.Row
        row=con.execute("select id,build_id,commit_ref,status,created_at,expires_at,url,result_json from previews where project_slug=? and status in ('active','validated') order by created_at desc limit 1",(slug,)).fetchone();con.close()
        if not row:return _linked_sgrep_source_preview(slug)
        now=int(time.time());status=str(row['status'] or '')
        if int(row['expires_at'] or 0) and int(row['expires_at'])<=now:status='expired'
        return {
            'status':status,'previewId':str(row['id'] or ''),'buildJobId':str(row['build_id'] or ''),
            'commit':str(row['commit_ref'] or ''),'createdAt':int(row['created_at'] or 0),'expiresAt':int(row['expires_at'] or 0),
            'url':('/cloudiff/portal/preview/'+str(row['id'])+'/' if status=='active' and row['id'] else ''),
        }
    except Exception:
        return _linked_sgrep_source_preview(slug)


def _existing_public_production(slug:str)->dict[str,Any]:
    # Existing public site, NOT a CloudIFF-managed production release.
    # Never synthesize a release number, acceptance, or artifact digest.
    if slug!='sgrep-v2' or not PORTAL_DB.exists():
        return {}
    try:
        with sqlite3.connect(f'file:{PORTAL_DB}?mode=ro',uri=True,timeout=10) as con:
            row=con.execute("""
                SELECT url, status, runtime_source, upstream_name
                  FROM project_external_production_links
                 WHERE project_slug=? AND status='externally_served_unversioned'
            """,(slug,)).fetchone()
        if not row or row[0]!='https://sgrep-v2.cloudiff.duckdns.org/':
            return {}
        if row[2]!='staging' or row[3]!='sgrep-v2-edge':
            return {}
        return {
            'status':'externally_served_unversioned',
            'url':row[0], 'versionUrl':'',
            'linkMode':'existing_public_endpoint',
            'sourceRuntime':'staging',
            'managedByCloudiffReleaseFlow':False,
            'productionReleaseVerified':False
        }
    except (sqlite3.Error,OSError):
        return {}


def _production(slug:str)->dict[str,Any]:
    if not PORTAL_DB.exists():return {}
    try:
        con=sqlite3.connect(f'file:{PORTAL_DB}?mode=ro',uri=True,timeout=10);con.row_factory=sqlite3.Row
        row=con.execute("select public_number,deploy_number,commit_sha,stable_hostname,version_hostname,published_at from project_publications where project_slug=? and status='published' and is_active=1 order by id desc limit 1",(slug,)).fetchone()
        alias=con.execute('select alias from project_publication_aliases where project_slug=?',(slug,)).fetchone();con.close()
        if not row:return _existing_public_production(slug)
        host=(str(alias['alias'])+'.cloudiff.duckdns.org') if alias and alias['alias'] else str(row['stable_hostname'] or '')
        return {
            'status':'published','deployNumber':int(row['deploy_number'] or 0),'commit':str(row['commit_sha'] or ''),
            'url':('https://'+host+'/' if host else ''),'versionUrl':('https://'+str(row['version_hostname'])+'/' if row['version_hostname'] else ''),
            'publishedAt':str(row['published_at'] or ''),
        }
    except Exception:
        return {}


def overview(slug:str,username:str,groups:list[str]|set[str])->dict[str,Any]:
    auth=authorization(slug,username,groups)
    if not auth.get('canRead'):raise PermissionError('forbidden')
    preview=_official_preview(slug,username,groups);production=_production(slug)
    environments=[]
    for environment in ENVIRONMENTS:
        config=_config(slug,environment,username,groups)
        runtime=_runtime(slug,environment,username,groups)
        data:dict[str,Any]={'name':environment,'configuration':config,'runtime':runtime,'url':'','artifact':'','status':'not_created'}
        if environment=='preview':
            data.update({'status':preview.get('status') or 'not_created','url':preview.get('url') or '', 'artifact':preview.get('commit') or preview.get('buildJobId') or '', 'expiresAt':int(preview.get('expiresAt') or 0),'previewId':preview.get('previewId') or '',
                         'linkMode':preview.get('linkMode') or '', 'runtimeContainer':preview.get('runtimeContainer') or '',
                         'bridgeContainer':preview.get('bridgeContainer') or '', 'sourceMode':preview.get('sourceMode') or '',
                         'managedByCloudiffPreviewFlow':preview.get('managedByCloudiffPreviewFlow') if preview.get('linkMode') else True})
        elif environment=='homologation':
            data.update({'status':runtime.get('status') or 'not_deployed','artifact':runtime.get('buildJobId') or ''})
        else:
            status=production.get('status') or runtime.get('status') or 'not_published'
            artifact=production.get('commit') or runtime.get('buildJobId') or ''
            data.update({'status':status,'url':production.get('url') or '', 'artifact':artifact,'deployNumber':int(production.get('deployNumber') or 0),'versionUrl':production.get('versionUrl') or '',
                         'linkMode':production.get('linkMode') or '', 'sourceRuntime':production.get('sourceRuntime') or '',
                         'managedByCloudiffReleaseFlow':production.get('managedByCloudiffReleaseFlow') if production.get('linkMode') else bool(production.get('status')=='published')})
        environments.append(data)
    return {
        'ok':True,'projectSlug':slug,'canWrite':bool(auth.get('canWrite')),'environments':environments,
        'effectsExecuted':False,'secretValuesIncluded':False,'secretReferencesIncluded':False,
    }


def handle_get(slug:str,username:str,groups:list[str]|set[str])->tuple[int,dict[str,Any]]:
    try:return 200,overview(slug,username,groups)
    except PermissionError:return 403,{'ok':False,'error':{'code':'forbidden','message':'Sem acesso ao projeto.'},'effectsExecuted':False,'secretValuesIncluded':False}
    except LookupError:return 404,{'ok':False,'error':{'code':'project_not_found'},'effectsExecuted':False,'secretValuesIncluded':False}
    except Exception as exc:return 503,{'ok':False,'error':{'code':'environment_overview_unavailable','detail':type(exc).__name__},'effectsExecuted':False,'secretValuesIncluded':False}
