import cloudif_portal_publications as _prodpub
import cloudif_ui_publications as _legacy_pub
import html,json,os,sqlite3,time,urllib.request
DB='/var/lib/cloudif/build-broker/builds.sqlite3'
POLICY='/etc/cloudif/runtime-policy.json'
PREVIEW_DB='/var/lib/cloudif/preview-broker/previews.sqlite3'
NODE24='/etc/cloudif/node24-homologation.json'
def node24_status():
 try:
  x=json.load(open(NODE24));return {'ready':bool(x.get('ok') and x.get('status')=='ready' and not x.get('scanner_blocked')),'sbom_components':x.get('sbom_components'),'scanner_counts':x.get('scanner_counts') or {},'node_version':x.get('node_version')}
 except Exception:return {'ready':False,'node_version':'24','sbom_components':0,'scanner_counts':{}}


PORTAL_DB='/var/lib/cloudif/portal/cloudif-portal.db'
def _production_summary(slug):
 try:
  con=sqlite3.connect('file:'+PORTAL_DB+'?mode=ro',uri=True);con.row_factory=sqlite3.Row
  row=con.execute("select version,commit_sha,public_number,published_at,detail_json from project_publications where project_slug=? and is_active=1 order by deploy_number desc limit 1",(slug,)).fetchone()
  if not row:con.close();return {'ready':False,'status':'versioned'}
  detail=json.loads(row['detail_json'] or '{}')
  rel=con.execute("select artifact_image_id from production_releases where project_slug=? and is_active=1 order by publication_number desc limit 1",(slug,)).fetchone()
  con.close()
  digest=str((rel['artifact_image_id'] if rel else detail.get('artifactImageId')) or '')
  return {'ready':True,'status':'published','version':row['version'],'publicNumber':int(row['public_number'] or 0),'commitSha':str(row['commit_sha'] or ''),'artifactImageId':digest,'snapshotId':str(detail.get('composeSnapshotId') or ''),'snapshotDigest':str(detail.get('snapshotDigest') or ''),'publishedAt':str(row['published_at'] or ''),'stableUrl':'https://'+str(row['public_number'])+'.cloudiff.duckdns.org/','sameArtifactAsHomologation':bool(detail.get('sameArtifactAsHomologation'))}
 except Exception:
  return {'ready':False,'status':'versioned'}

def data(visible):
 visible=[dict(p) if not isinstance(p,dict) else p for p in visible]
 allowed={str(p.get('slug')) for p in visible if p.get('slug')}
 policy=json.load(open(POLICY))
 rows=[]
 if os.path.exists(DB):
  c=sqlite3.connect('file:'+DB+'?mode=ro',uri=True);c.row_factory=sqlite3.Row
  for r in c.execute('SELECT id,project_slug,ref,framework,plan_digest,status,created_at,updated_at,attempts,result_json,next_attempt_at,dead_reason FROM builds ORDER BY created_at DESC LIMIT 100'):
   if r['project_slug'] not in allowed:continue
   x=dict(r);x['result']=json.loads(x.pop('result_json') or 'null');x['secrets_exposed']=False;rows.append(x)
 preview_by={}
 if os.path.exists(PREVIEW_DB):
  pc=sqlite3.connect('file:'+PREVIEW_DB+'?mode=ro',uri=True);pc.row_factory=sqlite3.Row
  for r in pc.execute("SELECT id,project_slug,status,expires_at,url,result_json FROM previews WHERE status IN ('active','validated') ORDER BY created_at DESC"):
   if r['project_slug'] in allowed and r['project_slug'] not in preview_by:
    x=dict(r);x['result']=json.loads(x.pop('result_json') or 'null');preview_by[r['project_slug']]=x
 by={s:[] for s in allowed}
 for x in rows:by.setdefault(x['project_slug'],[]).append(x)
 projects=[]
 for p in visible:
  slug=p.get('slug'); hist=by.get(slug,[]); current=hist[0] if hist else None
  projects.append({'slug':slug,'name':p.get('name') or slug,'framework_detected':(current or {}).get('framework'),'framework_selected':(current or {}).get('framework'),'runtime_policy_version':policy.get('policy_version'),'runtime_versions':policy.get('runtimes',{}).get('node',{}).get('versions',[]),'build_current':current,'build_history':hist[:10],'preview':({'ready':True,'status':preview_by[slug]['status'],'url':preview_by[slug]['url'],'expires_at':preview_by[slug]['expires_at']} if slug in preview_by else {'ready':False,'status':'not_configured'}),'production':_production_summary(slug),'rollback':{'ready':False,'status':'not_configured'}})
 return {'ok':True,'policy_version':policy.get('policy_version'),'frameworks':sorted(policy.get('frameworks',{})),'projects':projects,'builds':rows,'queue':{'queued':sum(x['status']=='queued' for x in rows),'running':sum(x['status']=='running' for x in rows),'failed':sum(x['status']=='failed' for x in rows),'dead_letter':sum(x['status']=='dead_letter' for x in rows)},'production_effects_enabled':True,'secrets_exposed':False}

def _identity_line(p):
 prod=p.get('production') or {}
 if not prod.get('ready'): return ''
 parts=[]
 ver=str(prod.get('version') or '')
 if ver: parts.append('<span class="pid-version">'+html.escape(ver)+'</span>')
 commit=str(prod.get('commitSha') or '')[:12]
 if commit: parts.append('<span class="pid-commit">commit '+html.escape(commit)+'</span>')
 digest=str(prod.get('snapshotDigest') or prod.get('artifactImageId') or '').replace('sha256:','')[:16]
 if digest: parts.append('<span class="pid-digest" title="digest do artefato">digest '+html.escape(digest)+'</span>')
 url=str(prod.get('stableUrl') or '')
 if url: parts.append('<a class="pid-url" href="'+html.escape(url)+'">producao</a>')
 return '<p class="publication-identity">'+' &middot; '.join(parts)+'</p>'

def render(visible):
 d=data(visible);cards=[]
 for p in d['projects']:
  controls=_legacy_pub.publication_panel(p['slug'],p.get('framework_detected') or '')
  cards.append(
   '<article class="publication-project card">'
   '<div class="publication-head"><div>'
   f'<h2>{html.escape(p["name"])}</h2><code>{html.escape(p["slug"])}</code>'
   '</div></div>'+_identity_line(p)+controls+'</article>'
  )
 return '<section class="publication-shell publication-projects-clean">'+''.join(cards)+'</section>'
