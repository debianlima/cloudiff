#!/usr/bin/env python3
import copy,json,os,re,subprocess,tempfile,shutil,ssl,time,threading
from http.server import ThreadingHTTPServer,BaseHTTPRequestHandler
from pathlib import Path
ENV=Path('/etc/cloudif/npm-publisher.env')
STATE=Path('/var/lib/cloudif-npm-publisher/state.json')
CONF=Path('/srv/cloudif/proxy/npm/data/nginx/custom/http.conf')
BEGIN='# CloudIF managed publications BEGIN'
END='# CloudIF managed publications END'
HOST='10.62.91.3'; PORT=18160
CERT_LOCK=threading.Lock()

def env():
 d={}
 for line in ENV.read_text().splitlines():
  if '=' in line:
   k,v=line.split('=',1); d[k]=v
 return d

def setting(name,default=''):
 try:
  if name in os.environ: return str(os.environ.get(name))
  return str(env().get(name,default))
 except Exception: return str(default)

def stage_hosts_enabled():
 return str(setting('CLOUDIF_PUBLICATION_STAGE_HOSTS','0')).strip().lower() in ('1','true','yes','on')

def publication_stage_name(num,publication_number):
 return f'{int(num)}-p{int(publication_number)}-publication'

def publication_stage_host(num,publication_number):
 return publication_stage_name(num,publication_number)+'.cloudiff.duckdns.org'

def version_projection_host(num,dep,version_data):
 data=version_data if isinstance(version_data,dict) else {}
 host=str(data.get('host') or '').strip().lower()
 if re.fullmatch(r'[0-9]{1,6}-[a-z0-9][a-z0-9-]{0,62}\.cloudiff\.duckdns\.org',host): return host
 return f'{int(num)}-d{int(dep)}.cloudiff.duckdns.org'

def _stage_cert_for(state,name,host):
 stage=(state.get('stages',{}) or {}).get(name) or {}
 cert=str(stage.get('cert') or '')
 if cert and cert_exists(cert) and cert_covers(cert,[host]): return cert
 return ensure_cert(f'cloudif-stage-{name}',[host])

def load_state():
 if not STATE.exists(): return {'projects':{}}
 return json.loads(STATE.read_text())

def save_state(s):
 tmp=STATE.with_suffix('.tmp'); tmp.write_text(json.dumps(s,ensure_ascii=False,indent=2)+'\n'); os.chmod(tmp,0o600); tmp.replace(STATE)

def run(cmd,timeout=180):
 p=subprocess.run(cmd,text=True,stdout=subprocess.PIPE,stderr=subprocess.PIPE,timeout=timeout)
 if p.returncode: raise RuntimeError(f"command_failed:{cmd[0]}:{p.stderr[-500:]}")
 return p.stdout

def cert_exists(name):
 # The name may originate from persisted publisher state. Never pass a
 # path-like label to the Docker/Certbot boundary or wait indefinitely for it.
 if not re.fullmatch(r'[A-Za-z0-9][A-Za-z0-9_.-]{0,127}',str(name)):
  return False
 try:
  p=subprocess.run(['docker','exec','cloudif-nginx-proxy-manager','test','-f',
   f'/etc/letsencrypt/live/{name}/fullchain.pem'],
   stdout=subprocess.PIPE,stderr=subprocess.PIPE,timeout=15)
  return p.returncode==0
 except (OSError,subprocess.TimeoutExpired):
  return False

def cert_covers(name, domains):
 # Never interpolate a persisted certificate label into a filesystem path.
 # Match *complete* DNS SAN entries and exclude certificates past their end.
 if not re.fullmatch(r'[A-Za-z0-9][A-Za-z0-9_.-]{0,127}',str(name)):
  return False
 path=f'/srv/cloudif/proxy/npm/letsencrypt/live/{name}/fullchain.pem'
 if not Path(path).is_file(): return False
 try:
  p=subprocess.run(['openssl','x509','-in',path,'-noout','-ext','subjectAltName'],
   text=True,stdout=subprocess.PIPE,stderr=subprocess.PIPE,timeout=15)
  if p.returncode: return False
  actual={match.lower().rstrip('.') for match in
    re.findall(r'\bDNS:([^,\s]+)',p.stdout,flags=re.I)}
  wanted={str(domain).strip().lower().rstrip('.') for domain in domains}
  if not wanted or not wanted.issubset(actual): return False
  valid=subprocess.run(['openssl','x509','-in',path,'-noout','-checkend','0'],
   text=True,stdout=subprocess.PIPE,stderr=subprocess.PIPE,timeout=15)
  return valid.returncode==0
 except (OSError,subprocess.TimeoutExpired):
  return False

def ensure_cert(name,domains):
 domains=sorted(set(str(d).strip().lower() for d in domains if d))
 with CERT_LOCK:
  if cert_exists(name) and cert_covers(name,domains): return name
  cmd=['docker','exec','cloudif-nginx-proxy-manager','certbot','certonly','--webroot','-w','/data/letsencrypt-acme-challenge','--cert-name',name]
  for d in domains: cmd += ['-d',d]
  cmd += ['--non-interactive','--agree-tos','--register-unsafely-without-email','--keep-until-expiring']
  if cert_exists(name): cmd += ['--force-renewal']
  run(cmd,timeout=300)
  if not cert_covers(name,domains): raise RuntimeError('certificate_san_mismatch:'+name)
  return name

def render(state):
 blocks=[]
 for tenant,v in sorted(state.get('tenants',{}).items()):
  if tenant == 'aluno':
   continue
  host=f'{tenant}.cloudiff.duckdns.org'; cert=v['cert']
  blocks.append(f'''server {{
    listen 80;
    listen [::]:80;
    server_name {host};
    location ^~ /.well-known/acme-challenge/ {{ root /data/letsencrypt-acme-challenge; default_type text/plain; }}
    location / {{ return 301 https://$host$request_uri; }}
}}
server {{
    listen 443 ssl;
    listen [::]:443 ssl;
    http2 on;
    server_name {host};
    ssl_certificate /etc/letsencrypt/live/{cert}/fullchain.pem;
    ssl_certificate_key /etc/letsencrypt/live/{cert}/privkey.pem;
    include conf.d/include/ssl-ciphers.conf;
    add_header Strict-Transport-Security "max-age=31536000; includeSubDomains" always;
    add_header X-Content-Type-Options nosniff always;
    add_header Referrer-Policy strict-origin-when-cross-origin always;
    add_header Content-Security-Policy "upgrade-insecure-requests; block-all-mixed-content" always;
    location / {{
        proxy_http_version 1.1;
        proxy_set_header Host $host;
        proxy_set_header X-Real-IP $remote_addr;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_set_header X-Forwarded-Proto https;
        proxy_set_header X-Forwarded-Host $host;
        proxy_set_header Upgrade $http_upgrade;
        proxy_set_header Connection "upgrade";
        proxy_pass http://10.62.92.7:8099;
    }}
}}''')
 for num_s,p in sorted(state.get('projects',{}).items(),key=lambda x:int(x[0])):
  num=int(num_s); active=int(p.get('active_deploy') or 0); stable=f'{num}.cloudiff.duckdns.org'; scert=str(p.get('stable_cert') or '')
  if active and scert:
   blocks.append(f'''server {{\n    listen 80;\n    listen [::]:80;\n    server_name {stable};\n    location ^~ /.well-known/acme-challenge/ {{ root /data/letsencrypt-acme-challenge; default_type text/plain; }}\n    location / {{ return 301 https://$host$request_uri; }}\n}}\nserver {{\n    listen 443 ssl;\n    listen [::]:443 ssl;\n    http2 on;\n    server_name {stable};\n    ssl_certificate /etc/letsencrypt/live/{scert}/fullchain.pem;\n    ssl_certificate_key /etc/letsencrypt/live/{scert}/privkey.pem;\n    include conf.d/include/ssl-ciphers.conf;\n    add_header Strict-Transport-Security "max-age=31536000; includeSubDomains" always;\n    add_header X-Content-Type-Options nosniff always;\n    add_header Content-Security-Policy "frame-ancestors 'self' https://cloudiff.duckdns.org" always;\n    location / {{\n        proxy_http_version 1.1;\n        proxy_set_header Host $host;\n        proxy_set_header X-Real-IP $remote_addr;\n        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;\n        proxy_set_header X-Forwarded-Proto https;\n        proxy_set_header X-Forwarded-Host $host;\n        proxy_set_header Upgrade $http_upgrade;\n        proxy_set_header Connection "upgrade";\n        proxy_pass http://10.62.91.2:18150;\n    }}\n}}''')
  stage_hosts={name+'.cloudiff.duckdns.org' for name in state.get('stages',{})}
  for dep_s,v in sorted(p.get('versions',{}).items(),key=lambda x:int(x[0])):
   dep=int(dep_s); host=version_projection_host(num,dep,v); cert=v['cert']
   if host in stage_hosts: continue
   blocks.append(f'''server {{\n    listen 80;\n    listen [::]:80;\n    server_name {host};\n    location ^~ /.well-known/acme-challenge/ {{ root /data/letsencrypt-acme-challenge; default_type text/plain; }}\n    location / {{ return 301 https://$host$request_uri; }}\n}}\nserver {{\n    listen 443 ssl;\n    listen [::]:443 ssl;\n    http2 on;\n    server_name {host};\n    ssl_certificate /etc/letsencrypt/live/{cert}/fullchain.pem;\n    ssl_certificate_key /etc/letsencrypt/live/{cert}/privkey.pem;\n    include conf.d/include/ssl-ciphers.conf;\n    add_header Strict-Transport-Security "max-age=31536000; includeSubDomains" always;\n    add_header X-Content-Type-Options nosniff always;\n    add_header Content-Security-Policy "frame-ancestors 'self' https://cloudiff.duckdns.org" always;\n    location / {{\n        proxy_http_version 1.1;\n        proxy_set_header Host $host;\n        proxy_set_header X-Real-IP $remote_addr;\n        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;\n        proxy_set_header X-Forwarded-Proto https;\n        proxy_set_header X-Forwarded-Host $host;\n        proxy_set_header Upgrade $http_upgrade;\n        proxy_set_header Connection "upgrade";\n        proxy_pass http://10.62.91.2:18150;\n    }}\n}}''')
 for stage_name,stage in sorted(state.get('stages',{}).items()):
  host=f'{stage_name}.cloudiff.duckdns.org';cert=str(stage.get('cert') or '')
  if not cert: continue
  blocks.append(f'''server {{
    listen 80;
    listen [::]:80;
    server_name {host};
    location ^~ /.well-known/acme-challenge/ {{ root /data/letsencrypt-acme-challenge; default_type text/plain; }}
    location / {{ return 301 https://$host$request_uri; }}
}}
server {{
    listen 443 ssl;
    listen [::]:443 ssl;
    http2 on;
    server_name {host};
    ssl_certificate /etc/letsencrypt/live/{cert}/fullchain.pem;
    ssl_certificate_key /etc/letsencrypt/live/{cert}/privkey.pem;
    include conf.d/include/ssl-ciphers.conf;
    add_header Strict-Transport-Security "max-age=31536000; includeSubDomains" always;
    add_header X-Content-Type-Options nosniff always;
    add_header Content-Security-Policy "frame-ancestors 'self' https://cloudiff.duckdns.org" always;
    location / {{
        proxy_http_version 1.1;
        proxy_set_header Host $host;
        proxy_set_header X-Real-IP $remote_addr;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_set_header X-Forwarded-Proto https;
        proxy_set_header X-Forwarded-Host $host;
        proxy_set_header Upgrade $http_upgrade;
        proxy_set_header Connection "upgrade";
        proxy_hide_header X-Frame-Options;
        proxy_hide_header Content-Security-Policy;
        proxy_pass http://10.62.91.2:18150;
    }}
}}''')
 for alias,a in sorted(state.get('aliases',{}).items()):
  num=int(a['public_number']); dep=int(a.get('active_deploy') or 0)
  stable_host=f'{alias}.cloudiff.duckdns.org'; stable_target=f'{num}.cloudiff.duckdns.org'; hostcert=str(a.get('cert') or '')
  # Alias HTTP always exists, even before certificate issuance. This makes the
  # ACME webroot bootstrap deterministic instead of depending on a default host.
  if dep<1:
   blocks.append('server {\n'
    '    listen 80;\n'
    '    listen [::]:80;\n'
    f'    server_name {stable_host};\n'
    '    location ^~ /.well-known/acme-challenge/ { root /data/letsencrypt-acme-challenge; default_type text/plain; }\n'
    '    location / { return 301 https://$host$request_uri; }\n'
    '}')
   if hostcert:
    blocks.append('server {\n'
     '    listen 443 ssl;\n'
     '    listen [::]:443 ssl;\n'
     '    http2 on;\n'
     f'    server_name {stable_host};\n'
     f'    ssl_certificate /etc/letsencrypt/live/{hostcert}/fullchain.pem;\n'
     f'    ssl_certificate_key /etc/letsencrypt/live/{hostcert}/privkey.pem;\n'
     '    include conf.d/include/ssl-ciphers.conf;\n'
     '    add_header Strict-Transport-Security "max-age=31536000; includeSubDomains" always;\n'
     '    add_header X-Content-Type-Options nosniff always;\n'
     '    add_header Referrer-Policy no-referrer always;\n'
     '    default_type text/html;\n'
     '    location / { return 503 "<!doctype html><html lang=pt-BR><head><meta charset=utf-8><meta name=viewport content=width=device-width,initial-scale=1><title>Aguardando publicação</title></head><body><main><h1>Aguardando publicação</h1><p>Este endereço está reservado e será ativado quando houver uma publicação P ativa.</p></main></body></html>"; }\n'
     '}')
   continue
  pairs=[(stable_host,hostcert,stable_target)]
  versions=a.get('versions',{})
  if not versions and a.get('version_cert'):
   versions={str(dep):{'cert':a['version_cert']}}
  for dep_s,version_data in sorted(versions.items(),key=lambda item:int(item[0])):
   version_dep=int(dep_s);pairs.append((f'{version_dep}.{alias}.cloudiff.duckdns.org',str(version_data.get('cert') or ''),version_projection_host(num,version_dep,version_data)))
  for host,hostcert,target in pairs:
   blocks.append('server {\n'
    '    listen 80;\n'
    '    listen [::]:80;\n'
    f'    server_name {host};\n'
    '    location ^~ /.well-known/acme-challenge/ { root /data/letsencrypt-acme-challenge; default_type text/plain; }\n'
    '    location / { return 301 https://$host$request_uri; }\n'
    '}')
   if not hostcert:
    continue
   blocks.append('server {\n'
    '    listen 443 ssl;\n'
    '    listen [::]:443 ssl;\n'
    '    http2 on;\n'
    f'    server_name {host};\n'
    f'    ssl_certificate /etc/letsencrypt/live/{hostcert}/fullchain.pem;\n'
    f'    ssl_certificate_key /etc/letsencrypt/live/{hostcert}/privkey.pem;\n'
    '    include conf.d/include/ssl-ciphers.conf;\n'
    '    add_header Strict-Transport-Security "max-age=31536000; includeSubDomains" always;\n'
    '    location ^~ /cloudiff/ {\n'
    '        proxy_http_version 1.1;\n'
    f'        proxy_set_header Host {target};\n'
    '        proxy_set_header X-Real-IP $remote_addr;\n'
    '        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;\n'
    '        proxy_set_header X-Forwarded-Proto https;\n'
    '        proxy_set_header X-Forwarded-Host $host;\n'
    '        proxy_pass http://10.62.92.7:8099;\n'
    '    }\n'
    '    location ^~ /cloudif/ {\n'
    '        proxy_http_version 1.1;\n'
    '        proxy_set_header Host $host;\n'
    '        proxy_set_header X-Real-IP $remote_addr;\n'
    '        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;\n'
    '        proxy_set_header X-Forwarded-Proto https;\n'
    '        proxy_set_header X-Forwarded-Host $host;\n'
    '        proxy_pass http://10.62.92.7:8099;\n'
    '    }\n'
    '    location / {\n'
    '        proxy_http_version 1.1;\n'
    '        proxy_set_header Host $host;\n'
    '        proxy_set_header X-Forwarded-Host $host;\n'
    '        proxy_set_header X-Forwarded-Proto https;\n'
    '        proxy_pass http://10.62.91.2:18150;\n'
    '    }\n'
    '}')
 block=BEGIN+'\n'+'\n\n'.join(blocks)+'\n'+END
 old=CONF.read_text(); backup=CONF.with_name(CONF.name+'.bkp-publisher-'+time.strftime('%Y%m%d-%H%M%S')); shutil.copy2(CONF,backup)
 if BEGIN in old and END in old:
  new=re.sub(re.escape(BEGIN)+r'.*?'+re.escape(END),block,old,flags=re.S)
 else: new=old.rstrip()+'\n\n'+block+'\n'
 CONF.write_text(new)
 try:
  run(['docker','exec','cloudif-nginx-proxy-manager','nginx','-t'],timeout=30)
  run(['docker','exec','cloudif-nginx-proxy-manager','nginx','-s','reload'],timeout=30)
 except Exception:
  shutil.copy2(backup,CONF)
  subprocess.run(['docker','exec','cloudif-nginx-proxy-manager','nginx','-s','reload'])
  raise

def _bootstrap_alias_http(state,num,dep,alias):
 aliases=state.setdefault('aliases',{})
 previous=copy.deepcopy(aliases.get(alias))
 item=aliases.setdefault(alias,{'public_number':int(num),'active_deploy':int(dep),'cert':'','versions':{}})
 item['public_number']=int(num);item['active_deploy']=int(dep);item.setdefault('cert','');item.setdefault('versions',{})
 if int(dep)>0:item['versions'].setdefault(str(int(dep)),{'cert':''})
 render(state)
 return previous

def _restore_alias_after_bootstrap(state,alias,previous):
 aliases=state.setdefault('aliases',{})
 if previous is None:aliases.pop(alias,None)
 else:aliases[alias]=previous
 render(state)


def reserve_alias(state,num,alias):
 num=int(num);alias=str(alias or '').strip().lower()
 if not (1<=num<=999999999):raise ValueError('invalid_number')
 if not re.fullmatch(r'[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?',alias) or alias.isdigit():raise ValueError('invalid_alias')
 aliases=state.setdefault('aliases',{})
 if alias in state.get('tenants',{}):raise ValueError('alias_in_use')
 current=aliases.get(alias)
 if current and int(current.get('public_number') or 0)!=num:raise ValueError('alias_in_use')
 stable=f'{alias}.cloudiff.duckdns.org';cert=str((current or {}).get('cert') or '')
 if not cert:
  previous=_bootstrap_alias_http(state,num,0,alias)
  try:cert=ensure_cert(f'cloudif-alias-{alias}',[stable])
  except Exception:
   _restore_alias_after_bootstrap(state,alias,previous);raise
 item=aliases.setdefault(alias,{'public_number':num,'active_deploy':0,'cert':cert,'versions':{}})
 item['public_number']=num;item['active_deploy']=0;item['cert']=cert;item.setdefault('versions',{});item['status']='reserved';item['updated_at']=time.strftime('%Y-%m-%dT%H:%M:%SZ',time.gmtime())
 return {'ok':True,'alias':alias,'stable_url':'https://'+stable+'/','active':False,'reserved':True}


def ensure_alias(state,num,dep,alias,publication=None):
 if not re.fullmatch(r'[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?',alias) or alias.isdigit(): raise ValueError('invalid_alias')
 num=int(num);dep=int(dep)
 aliases=state.setdefault('aliases',{})
 if alias in state.get('tenants',{}): raise ValueError('alias_in_use')
 current=aliases.get(alias)
 if current and int(current.get('public_number'))!=num: raise ValueError('alias_in_use')
 project_version=((state.get('projects',{}).get(str(num)) or {}).get('versions') or {}).get(str(dep)) or {}
 target_host=str(project_version.get('host') or '').strip().lower() or f'{num}-d{dep}.cloudiff.duckdns.org'
 stable=f'{alias}.cloudiff.duckdns.org'; version=f'{dep}.{alias}.cloudiff.duckdns.org'
 cert=str((current or {}).get('cert') or '');version_cert=str((((current or {}).get('versions') or {}).get(str(dep)) or {}).get('cert') or '')
 if not cert or not version_cert:
  previous=_bootstrap_alias_http(state,num,dep,alias)
  try:
   if not cert:cert=ensure_cert(f'cloudif-alias-{alias}',[stable])
   if not version_cert:version_cert=ensure_cert(f'cloudif-alias-{alias}-d{dep}',[version])
  except Exception:
   _restore_alias_after_bootstrap(state,alias,previous);raise
 item=aliases.setdefault(alias,{'public_number':num,'active_deploy':dep,'cert':cert,'versions':{}})
 item['public_number']=num;item['active_deploy']=dep;item['cert']=cert;item.setdefault('versions',{});item['status']='active';item['updated_at']=time.strftime('%Y-%m-%dT%H:%M:%SZ',time.gmtime())
 record={'cert':version_cert,'host':target_host}
 if publication not in (None,''): record['publication_number']=int(publication)
 item['versions'][str(dep)]=record
 return {'ok':True,'alias':alias,'stable_url':'https://'+stable+'/','version_url':'https://'+version+'/','active':True,'reserved':False}

def ensure_version(state,num,dep,publication=None):
 num=int(num);dep=int(dep)
 if not (1 <= num <= 999999999 and 1 <= dep <= 999999): raise ValueError('invalid_number')
 p=state.setdefault('projects',{}).setdefault(str(num),{'active_deploy':0,'versions':{}})
 p.setdefault('versions',{})
 if publication is not None and str(publication).strip()!='':
  publication=int(publication)
  if not (1 <= publication <= 999999): raise ValueError('invalid_publication')
  name=publication_stage_name(num,publication);host=publication_stage_host(num,publication)
  cert=_stage_cert_for(state,name,host)
  p['versions'][str(dep)]={'cert':cert,'host':host,'projection':'stage','stage_code':'P'+str(publication),'publication_number':publication,'created_at':time.strftime('%Y-%m-%dT%H:%M:%SZ',time.gmtime())}
  return {'ok':True,'public_number':num,'deploy_number':dep,'publication_number':publication,'stage_code':'P'+str(publication),'projection':'stage','version_url':'https://'+host+'/'}
 version=f'{num}-d{dep}.cloudiff.duckdns.org'
 existing=dict(p['versions'].get(str(dep)) or {})
 cert=str(existing.get('cert') or '') or ensure_cert(f'cloudif-p{num}-d{dep}',[version])
 existing.update({'cert':cert,'projection':'deploy','created_at':existing.get('created_at') or time.strftime('%Y-%m-%dT%H:%M:%SZ',time.gmtime())})
 p['versions'][str(dep)]=existing
 return {'ok':True,'public_number':num,'deploy_number':dep,'projection':'deploy','version_url':'https://'+version+'/'}

def version_publish(payload):
 state=load_state();result=ensure_version(state,int(payload.get('public_number')),int(payload.get('deploy_number')),payload.get('publication_number'));render(state);save_state(state);return result

def ensure_stage(state,num,stage,number):
 num=int(num);number=int(number);stage=str(stage or '').strip().lower();labels={'preview':('w','preview'),'homologation':('h','homologation'),'publication':('p','publication')}
 if stage not in labels or not (1 <= num <= 999999999 and 1 <= number <= 999999):raise ValueError('invalid_stage')
 letter,label=labels[stage];name=f'{num}-{letter}{number}-{label}';host=name+'.cloudiff.duckdns.org'
 old_cert=str((state.get('stages',{}).get(name) or {}).get('cert') or '')
 # An old persisted cert reference is not proof that a current SAN covers
 # this stage host. On a mismatch use a dedicated stage certificate instead
 # of force-renewing a shared certificate for only one of its consumers.
 if old_cert and cert_exists(old_cert) and cert_covers(old_cert,[host]):
  cert=old_cert
 else:
  cert=ensure_cert(f'cloudif-stage-{name}',[host])
 state.setdefault('stages',{})[name]={'public_number':num,'stage':stage,'number':number,'cert':cert,'updated_at':time.strftime('%Y-%m-%dT%H:%M:%SZ',time.gmtime())}
 return {'ok':True,'public_number':num,'stage':stage,'number':number,'stage_code':letter.upper()+str(number),'hostname':host,'url':'https://'+host+'/'}

def stage_publish(payload):
 state=load_state();result=ensure_stage(state,int(payload.get('public_number')),payload.get('stage'),int(payload.get('number')));render(state);save_state(state);return result



def stage_delete(payload):
 num=int(payload.get('public_number'));number=int(payload.get('number'));stage=str(payload.get('stage') or '').strip().lower();labels={'preview':('w','preview'),'homologation':('h','homologation'),'publication':('p','publication')}
 if stage not in labels or not (1 <= num <= 999999999 and 1 <= number <= 999999):raise ValueError('invalid_stage')
 letter,label=labels[stage];name=f'{num}-{letter}{number}-{label}';state=load_state();removed=state.setdefault('stages',{}).pop(name,None);render(state);save_state(state)
 return {'ok':True,'public_number':num,'stage':stage,'number':number,'removed':bool(removed),'certificate_preserved':str((removed or {}).get('cert') or '')}

def alias_publish(payload):
 num=int(payload.get('public_number')); dep=int(payload.get('deploy_number') or 0); alias=str(payload.get('alias') or '').strip().lower()
 state=load_state(); result=(ensure_alias(state,num,dep,alias) if dep>0 else reserve_alias(state,num,alias)); render(state); save_state(state); return result

def publish(payload):
 num=int(payload.get('public_number')); dep=int(payload.get('deploy_number'))
 if not (1 <= num <= 999999999 and 1 <= dep <= 999999): raise ValueError('invalid_number')
 publication=payload.get('publication_number')
 use_stage=stage_hosts_enabled()
 if use_stage and (publication is None or str(publication).strip()==''): raise ValueError('publication_number_required')
 stable=f'{num}.cloudiff.duckdns.org'
 state=load_state()
 version_info=ensure_version(state,num,dep,publication if use_stage else None)
 version=str(version_info.get('version_url') or '').split('://',1)[-1].strip('/')
 p=state.setdefault('projects',{}).setdefault(str(num),{'active_deploy':dep,'versions':{}})
 # Reuse the combined pilot certificate when present, otherwise use separate certificates.
 if (not use_stage) and num==1006 and cert_exists('cloudif-p1006'):
  stable_cert='cloudif-p1006'
  if dep == 1:
   version_cert='cloudif-p1006'
  else:
   existing_v = p.get('versions',{}).get(str(dep),{}).get('cert')
   if existing_v == 'cloudif-p1006': existing_v = ''
   version_cert=existing_v or ensure_cert(f'cloudif-p{num}-d{dep}',[version])
 else:
  stable_cert=p.get('stable_cert') or ensure_cert(f'cloudif-p{num}',[stable])
  version_cert=str((p.get('versions',{}).get(str(dep)) or {}).get('cert') or '') or ensure_cert(f'cloudif-p{num}-d{dep}',[version])
 p['stable_cert']=stable_cert; p['active_deploy']=dep
 record=dict(p.setdefault('versions',{}).get(str(dep)) or {})
 record.update({'cert':version_cert,'created_at':record.get('created_at') or time.strftime('%Y-%m-%dT%H:%M:%SZ',time.gmtime())})
 p['versions'][str(dep)]=record
 alias=str(payload.get('alias') or '').strip().lower()
 if alias: ensure_alias(state,num,dep,alias,publication if use_stage else None)
 render(state); save_state(state)
 return {'ok':True,'public_number':num,'deploy_number':dep,'projection':version_info.get('projection'),'stable_url':'https://'+stable+'/','version_url':'https://'+version+'/'}

def unpublish(payload):
 num=int(payload.get('public_number'))
 state=load_state(); projects=state.setdefault('projects',{})
 removed=projects.pop(str(num),None)
 aliases=state.setdefault('aliases',{})
 removed_aliases=[]
 for alias,data in list(aliases.items()):
  if int(data.get('public_number') or 0)==num:
   aliases.pop(alias,None);removed_aliases.append(alias)
 stages=state.setdefault('stages',{});removed_stages=[];preserved_certificates=[]
 for name,data in list(stages.items()):
  if int((data or {}).get('public_number') or 0)==num:
   removed_stage=stages.pop(name,None) or {};removed_stages.append(name)
   cert=str(removed_stage.get('cert') or '')
   if cert:preserved_certificates.append(cert)
 render(state);save_state(state)
 return {'ok':True,'public_number':num,'removed':bool(removed),'removed_aliases':removed_aliases,'removed_stages':sorted(removed_stages),'certificates_preserved':sorted(set(preserved_certificates))}

def ensure_tenant(payload):
 tenant=str(payload.get('tenant') or '').strip().lower()
 if not re.fullmatch(r'[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?',tenant): raise ValueError('invalid_tenant')
 host=f'{tenant}.cloudiff.duckdns.org'; cert=ensure_cert(f'cloudif-tenant-{tenant}',[host])
 state=load_state(); state.setdefault('tenants',{})[tenant]={'cert':cert,'updated_at':time.strftime('%Y-%m-%dT%H:%M:%SZ',time.gmtime())}
 render(state); save_state(state)
 return {'ok':True,'tenant':tenant,'hostname':host,'url':'https://'+host+'/','certificate':cert}

def remove_tenant(payload):
 tenant=str(payload.get('tenant') or '').strip().lower()
 if not re.fullmatch(r'[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?',tenant): raise ValueError('invalid_tenant')
 state=load_state(); removed=state.setdefault('tenants',{}).pop(tenant,None)
 render(state); save_state(state)
 return {'ok':True,'tenant':tenant,'removed':bool(removed),'certificate_preserved':str((removed or {}).get('cert') or '')}

class H(BaseHTTPRequestHandler):
 def _json(self,code,obj):
  raw=json.dumps(obj,ensure_ascii=False).encode(); self.send_response(code); self.send_header('Content-Type','application/json'); self.send_header('Content-Length',str(len(raw))); self.end_headers(); self.wfile.write(raw)
 def _auth(self):
  import hmac
  return hmac.compare_digest(self.headers.get('X-CloudIF-Token',''),env().get('NPM_PUBLISHER_TOKEN',''))
 def do_GET(self):
  if self.path=='/health': return self._json(200,{'ok':True,'service':'cloudif-npm-publisher'})
  return self._json(404,{'ok':False,'error':'not_found'})
 def do_POST(self):
  if not self._auth(): return self._json(403,{'ok':False,'error':'forbidden'})
  try:
   n=int(self.headers.get('Content-Length','0')); payload=json.loads(self.rfile.read(n) or b'{}')
   if self.path=='/publish': return self._json(200,publish(payload))
   if self.path=='/version': return self._json(200,version_publish(payload))
   if self.path=='/stage': return self._json(200,stage_publish(payload))
   if self.path=='/stage/delete': return self._json(200,stage_delete(payload))
   if self.path=='/alias': return self._json(200,alias_publish(payload))
   if self.path=='/unpublish': return self._json(200,unpublish(payload))
   if self.path=='/tenant': return self._json(200,ensure_tenant(payload))
   if self.path=='/tenant/delete': return self._json(200,remove_tenant(payload))
   return self._json(404,{'ok':False,'error':'not_found'})
  except Exception as e: return self._json(422,{'ok':False,'error':type(e).__name__,'detail':str(e)[:500]})
 def log_message(self,fmt,*args): pass
if __name__=='__main__': ThreadingHTTPServer((HOST,PORT),H).serve_forever()
