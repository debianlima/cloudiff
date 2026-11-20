#!/usr/bin/env python3
import hashlib,json,os,re,sqlite3,subprocess,time,urllib.request,hmac
from http.server import BaseHTTPRequestHandler,ThreadingHTTPServer
DB=os.environ.get('CLOUDIF_PRODUCTION_HOMOLOGATION_DB','/var/lib/cloudif/production-homologation/state.sqlite3')
TOKEN=os.environ.get('CLOUDIF_PRODUCTION_HOMOLOGATION_TOKEN','')
HOST=os.environ.get('CLOUDIF_PRODUCTION_HOMOLOGATION_HOST','10.62.91.2')
PORT=int(os.environ.get('CLOUDIF_PRODUCTION_HOMOLOGATION_PORT','18217'))
NETWORK=os.environ.get('CLOUDIF_PRODUCTION_HOMOLOGATION_NETWORK','cloudif-publications')
ALIAS=os.environ.get('CLOUDIF_PRODUCTION_HOMOLOGATION_ALIAS','cloudif-prod-homologation')
ALLOWED_PROJECT=os.environ.get('CLOUDIF_PRODUCTION_HOMOLOGATION_PROJECT','atalhos-cloudif-iff1860746')
SHA256=re.compile(r'^[0-9a-f]{64}$');IMAGE_ID=re.compile(r'^sha256:[0-9a-f]{64}$');EXECUTION_ID=re.compile(r'^exe_[0-9a-f]{24}$');ROLLBACK_ID=re.compile(r'^rbk_[0-9a-f]{24}$')
PROVENANCE_FIELDS={'project_slug','build_id','artifact_image_id','immutable_source_digest','attestation_signature','homologation_digest','execution_id'}
def canonical_json(value):return json.dumps(value,sort_keys=True,separators=(',',':'))
def db():
 c=sqlite3.connect(DB);c.row_factory=sqlite3.Row;c.execute('PRAGMA journal_mode=WAL');c.execute('CREATE TABLE IF NOT EXISTS releases(id INTEGER PRIMARY KEY AUTOINCREMENT,execution_id TEXT UNIQUE,project_slug TEXT,image_id TEXT,container_name TEXT,status TEXT,created_at INTEGER,activated_at INTEGER,removed_at INTEGER,previous_release_id INTEGER,health_sha256 TEXT,result_json TEXT)');c.execute('CREATE TABLE IF NOT EXISTS state(key TEXT PRIMARY KEY,value TEXT)')
 cols={r[1] for r in c.execute('PRAGMA table_info(releases)')}
 for name in ('build_id','immutable_source_digest','attestation_signature','homologation_digest','provenance_digest'):
  if name not in cols:c.execute('ALTER TABLE releases ADD COLUMN '+name+' TEXT')
 c.commit();return c
def auth(headers):return bool(TOKEN) and hmac.compare_digest(headers.get('Authorization',''),'Bearer '+TOKEN)
def current(c):
 r=c.execute("select r.* from state s join releases r on r.id=cast(s.value as integer) where s.key='current_release_id'").fetchone();return dict(r) if r else None
def homologation_material(a):
 if set(a)!=PROVENANCE_FIELDS:raise ValueError('invalid_request')
 slug=str(a['project_slug']).strip();build_id=str(a['build_id']).strip();image_id=str(a['artifact_image_id']).strip().lower();source=str(a['immutable_source_digest']).strip().lower();signature=str(a['attestation_signature']).strip().lower();approved=str(a['homologation_digest']).strip().lower();eid=str(a['execution_id']).strip()
 if not slug or slug!=ALLOWED_PROJECT:raise ValueError('project_not_allowed')
 if not re.fullmatch(r'build_[0-9a-f]{24}',build_id):raise ValueError('invalid_build_id')
 if not IMAGE_ID.fullmatch(image_id):raise ValueError('invalid_image_id')
 if not SHA256.fullmatch(source):raise ValueError('invalid_immutable_source_digest')
 if not SHA256.fullmatch(signature):raise ValueError('invalid_attestation_signature')
 if not SHA256.fullmatch(approved):raise ValueError('invalid_homologation_digest')
 if not EXECUTION_ID.fullmatch(eid):raise ValueError('invalid_execution_id')
 canonical={'action':'deployment.production.homologation.deploy','project_slug':slug,'build_id':build_id,'artifact_image_id':image_id,'immutable_source_digest':source,'attestation_signature':signature,'target':'production-homologation','atomic_switch':True}
 calculated=hashlib.sha256(canonical_json(canonical).encode()).hexdigest()
 if not hmac.compare_digest(calculated,approved):raise ValueError('homologation_digest_mismatch')
 provenance=hashlib.sha256(canonical_json(canonical|{'homologation_digest':approved}).encode()).hexdigest()
 return canonical|{'homologation_digest':approved,'execution_id':eid,'provenance_digest':provenance}
def image_proof(image_id):
 try:x=json.loads(subprocess.check_output(['docker','image','inspect',image_id],text=True))[0]
 except Exception:raise ValueError('image_not_found')
 actual=str(x.get('Id') or '').lower();user=str((x.get('Config') or {}).get('User') or '')
 if not hmac.compare_digest(actual,image_id):raise ValueError('image_digest_mismatch')
 if user.split(':')[0] in ('','0','root'):raise ValueError('image_not_rootless')
 return {'id':actual,'user':user}
def running(name):return subprocess.run(['docker','inspect','-f','{{.State.Running}}',name],capture_output=True,text=True).stdout.strip()=='true'
def smoke(name):
 x=json.loads(subprocess.check_output(['docker','inspect',name],text=True))[0];ip=str((((x.get('NetworkSettings') or {}).get('Networks') or {}).get(NETWORK) or {}).get('IPAddress') or '')
 if not ip:raise RuntimeError('candidate_ip_missing')
 with urllib.request.urlopen('http://'+ip+':8080/__cloudif_health',timeout=10) as response:body=response.read();code=response.status
 if code!=200:raise RuntimeError('candidate_smoke_failed')
 return {'status':code,'sha256':hashlib.sha256(body).hexdigest(),'size':len(body)}
def connect_alias(name):subprocess.run(['docker','network','connect','--alias',ALIAS,NETWORK,name],check=True,stdout=subprocess.DEVNULL)
def disconnect(name):subprocess.run(['docker','network','disconnect',NETWORK,name],stdout=subprocess.DEVNULL,stderr=subprocess.DEVNULL)
def connect_plain(name):
 x=json.loads(subprocess.check_output(['docker','inspect',name],text=True))[0];nets=((x.get('NetworkSettings') or {}).get('Networks') or {})
 if NETWORK not in nets:subprocess.run(['docker','network','connect',NETWORK,name],check=True,stdout=subprocess.DEVNULL)
def create_container(image_id,execution_id):
 name='cloudif-prod-h-'+execution_id[-12:];subprocess.run(['docker','rm','-f',name],stdout=subprocess.DEVNULL,stderr=subprocess.DEVNULL)
 subprocess.run(['docker','create','--name',name,'--read-only','--user','65532:65532','--tmpfs','/tmp:rw,noexec,nosuid,size=16m,mode=1777','--memory','128m','--pids-limit','128','--cap-drop','ALL','--security-opt','no-new-privileges',image_id],check=True,stdout=subprocess.DEVNULL)
 subprocess.run(['docker','network','connect',NETWORK,name],check=True,stdout=subprocess.DEVNULL);subprocess.run(['docker','start',name],check=True,stdout=subprocess.DEVNULL);time.sleep(2)
 if not running(name):raise RuntimeError('candidate_not_running')
 return name
def deploy(a):
 material=homologation_material(a);proof=image_proof(material['artifact_image_id']);c=db();existing=c.execute('select * from releases where execution_id=?',(material['execution_id'],)).fetchone()
 if existing:
  row=dict(existing)
  if row.get('provenance_digest')!=material['provenance_digest'] or row.get('image_id')!=proof['id']:raise ValueError('execution_provenance_mismatch')
  result=json.loads(row.get('result_json') or '{}');return result|{'release_id':row['id'],'idempotent':True}
 prev=current(c);name=create_container(proof['id'],material['execution_id']);before=smoke(name)
 if prev:disconnect(prev['container_name'])
 disconnect(name);connect_alias(name);time.sleep(1);after=smoke(name);t=int(time.time())
 result={'ok':True,'status':'active','project_slug':material['project_slug'],'artifact_image_id':proof['id'],'build_id':material['build_id'],'immutable_source_digest':material['immutable_source_digest'],'homologation_digest':material['homologation_digest'],'provenance_digest':material['provenance_digest'],'container_name':name,'pre_switch_smoke':before,'post_switch_smoke':after,'atomic_switch':True,'rollback_ready':bool(prev),'secrets_exposed':False}
 cur=c.execute('insert into releases(execution_id,project_slug,image_id,container_name,status,created_at,activated_at,removed_at,previous_release_id,health_sha256,result_json,build_id,immutable_source_digest,attestation_signature,homologation_digest,provenance_digest) values(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)',(material['execution_id'],material['project_slug'],proof['id'],name,'active',t,t,0,prev['id'] if prev else None,after['sha256'],json.dumps(result,separators=(',',':')),material['build_id'],material['immutable_source_digest'],material['attestation_signature'],material['homologation_digest'],material['provenance_digest'])).lastrowid
 if prev:c.execute("update releases set status='standby' where id=?",(prev['id'],))
 c.execute("insert into state(key,value) values('current_release_id',?) on conflict(key) do update set value=excluded.value",(str(cur),));c.commit();return result|{'release_id':cur,'idempotent':False}
def rollback(a):
 if set(a)!={'project_slug','execution_id'} or str(a.get('project_slug') or '')!=ALLOWED_PROJECT:raise ValueError('invalid_request')
 if not ROLLBACK_ID.fullmatch(str(a.get('execution_id') or '')):raise ValueError('invalid_execution_id')
 c=db();cur=current(c)
 if not cur:raise ValueError('current_release_missing')
 old=c.execute('select * from releases where id=?',(cur['previous_release_id'],)).fetchone()
 if not old:raise ValueError('previous_release_missing')
 old=dict(old)
 if not old.get('provenance_digest'):raise ValueError('previous_release_provenance_missing')
 if not running(old['container_name']):raise RuntimeError('previous_container_not_running')
 connect_plain(old['container_name']);before=smoke(old['container_name']);disconnect(cur['container_name']);connect_plain(cur['container_name']);disconnect(old['container_name']);connect_alias(old['container_name']);time.sleep(1);after=smoke(old['container_name']);t=int(time.time())
 c.execute("update releases set status='rolled_back',removed_at=? where id=?",(t,cur['id']));c.execute("update releases set status='active',activated_at=? where id=?",(t,old['id']));c.execute("update state set value=? where key='current_release_id'",(str(old['id']),));c.commit()
 return {'ok':True,'status':'rolled_back','project_slug':ALLOWED_PROJECT,'from_release_id':cur['id'],'to_release_id':old['id'],'artifact_image_id':old['image_id'],'provenance_digest':old['provenance_digest'],'pre_switch_smoke':before,'post_switch_smoke':after,'atomic_switch':True,'secrets_exposed':False}
def status():
 c=db();cur=current(c);hist=[dict(r) for r in c.execute('select id,execution_id,project_slug,image_id,build_id,immutable_source_digest,homologation_digest,provenance_digest,container_name,status,created_at,activated_at,previous_release_id,health_sha256 from releases order by id desc limit 10')]
 return {'ok':True,'project_slug':ALLOWED_PROJECT,'current':cur,'history':hist,'public_path':'/production-homologation/'+ALLOWED_PROJECT+'/','provenance_required':True,'secrets_exposed':False}
class H(BaseHTTPRequestHandler):
 def log_message(self,*args):pass
 def sendj(self,code,value):
  body=json.dumps(value,separators=(',',':')).encode();self.send_response(code);self.send_header('Content-Type','application/json');self.send_header('Cache-Control','no-store');self.send_header('X-Content-Type-Options','nosniff');self.send_header('Content-Length',str(len(body)));self.end_headers();self.wfile.write(body)
 def do_GET(self):
  if self.path=='/health':return self.sendj(200,{'ok':True,'service':'production-homologation-executor','project_slug':ALLOWED_PROJECT,'atomic_switch':True,'provenance_required':True,'secrets_exposed':False})
  if not auth(self.headers):return self.sendj(401,{'ok':False,'error':'unauthorized'})
  if self.path=='/v1/status':return self.sendj(200,status())
  return self.sendj(404,{'ok':False,'error':'not_found'})
 def do_POST(self):
  if not auth(self.headers):return self.sendj(401,{'ok':False,'error':'unauthorized'})
  try:a=json.loads(self.rfile.read(int(self.headers.get('Content-Length','0'))) or b'{}')
  except Exception:return self.sendj(400,{'ok':False,'error':'invalid_json'})
  try:
   if self.path=='/v1/deploy':return self.sendj(200,deploy(a))
   if self.path=='/v1/rollback':return self.sendj(200,rollback(a))
   return self.sendj(404,{'ok':False,'error':'not_found'})
  except ValueError as error:return self.sendj(400,{'ok':False,'error':str(error)})
  except Exception:return self.sendj(502,{'ok':False,'error':'operation_failed','secrets_exposed':False})
if __name__=='__main__':ThreadingHTTPServer((HOST,PORT),H).serve_forever()