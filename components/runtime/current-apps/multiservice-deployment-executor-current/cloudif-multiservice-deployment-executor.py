#!/usr/bin/env python3
from __future__ import annotations

import fcntl
import hashlib
import hmac
import json
import os
import re
import secrets
import shlex
import shutil
import sqlite3
import subprocess
import tempfile
import time
import urllib.error
import urllib.request
from http.server import BaseHTTPRequestHandler,ThreadingHTTPServer
from pathlib import Path
from typing import Any

HOST=os.environ.get('CLOUDIF_MULTISERVICE_DEPLOYMENT_EXECUTOR_HOST','10.62.91.2')
PORT=int(os.environ.get('CLOUDIF_MULTISERVICE_DEPLOYMENT_EXECUTOR_PORT','18230'))
TOKEN=(os.environ.get('CLOUDIF_MULTISERVICE_DEPLOYMENT_EXECUTOR_TOKEN') or '').strip()
DB_PATH=Path(os.environ.get('CLOUDIF_MULTISERVICE_DEPLOYMENT_EXECUTOR_DB','/var/lib/cloudif/multiservice-deployment-executor/deployments.db'))
RUN_DIR=Path(os.environ.get('CLOUDIF_MULTISERVICE_DEPLOYMENT_RUN_DIR','/run/cloudif-multiservice-deployment'))
MAX_BODY=2*1024*1024
MAX_SERVICES=16
DEPLOYMENT_RE=re.compile(r'^dep_[a-f0-9]{24}$')
BUILD_RE=re.compile(r'^build_[a-f0-9]{24}$')
SLUG_RE=re.compile(r'^[a-z0-9][a-z0-9-]{0,62}$')
SERVICE_RE=re.compile(r'^[a-z][a-z0-9-]{0,31}$')
IMAGE_RE=re.compile(r'^sha256:[a-f0-9]{64}$')
SHA_RE=re.compile(r'^[a-f0-9]{64}$')
ENV_NAME_RE=re.compile(r'^[A-Za-z_][A-Za-z0-9_]{0,127}$')
ENVIRONMENTS={'homologation','production'}
MONGODB_IMAGE_ID='sha256:2ef525f154744fbbe650043a9c6a1097d8e0f299db6ef7695e05e81d0b620dde'
MONGODB_IMAGE_REF='cgr.dev/chainguard/mongodb@sha256:2ef525f154744fbbe650043a9c6a1097d8e0f299db6ef7695e05e81d0b620dde'
MONGODB_VARIABLE_KEYS={'host','port','database','username','password'}
MONGODB_MEMORY_LIMIT='768m'
PUBLICATION_NETWORK='cloudif-publications'
PUBLICATION_BRIDGE_IMAGE_ID='sha256:65645c7bb6a0661892a8b03b89d0743208a18dd2f3f17a54ef4b76fb8e2f2a10'
PUBLICATION_BRIDGE_IMAGE_REF='nginx@sha256:65645c7bb6a0661892a8b03b89d0743208a18dd2f3f17a54ef4b76fb8e2f2a10'
PUBLICATION_BRIDGE_ROOT=Path(os.environ.get('CLOUDIF_MULTISERVICE_DEPLOYMENT_BRIDGE_DIR','/var/lib/cloudif/multiservice-deployment-executor/bridges'))
COMPOSE_SNAPSHOT_ROOT=Path(os.environ.get('CLOUDIF_COMPOSE_SNAPSHOT_ROOT',str(DB_PATH.parent/'compose-snapshots')))
COMPOSE_RUNTIME_ROOT=Path(os.environ.get('CLOUDIF_COMPOSE_RUNTIME_ROOT',str(DB_PATH.parent/'compose-runtime')))
COMPOSE_SNAPSHOT_RE=re.compile(r'^snap_[a-f0-9]{24}$')
COMPOSE_SNAPSHOT_MAX_BYTES=int(os.environ.get('CLOUDIF_COMPOSE_SNAPSHOT_MAX_BYTES',str(16*1024*1024*1024)))
COMPOSE_EPHEMERAL_PREFIXES=('/run','/tmp','/var/run','/var/cache','/var/log')
SNAPSHOT_ARCHIVE_ATTEMPTS=max(1,min(5,int(os.environ.get('CLOUDIF_SNAPSHOT_ARCHIVE_ATTEMPTS','3'))))
SNAPSHOT_ARCHIVE_RETRY_DELAY_SECONDS=max(0.0,min(5.0,float(os.environ.get('CLOUDIF_SNAPSHOT_ARCHIVE_RETRY_DELAY_SECONDS','1.0'))))
COMPOSE_DANGEROUS_CAPS={'SYS_ADMIN','SYS_MODULE','SYS_PTRACE','NET_ADMIN','DAC_READ_SEARCH','SYS_RAWIO'}


class DeploymentError(RuntimeError):
    def __init__(self,code:str,message:str,status:int=422,detail:Any=None):
        super().__init__(code);self.code=code;self.message=message;self.status=status;self.detail=detail
    def as_dict(self):
        out={'code':self.code,'message':self.message,'documentation':'multiservice-deployment-v1'}
        if self.detail is not None:out['detail']=self.detail
        return out


def canonical(value:Any)->bytes:
    return json.dumps(value,ensure_ascii=False,sort_keys=True,separators=(',',':')).encode()


def db()->sqlite3.Connection:
    DB_PATH.parent.mkdir(parents=True,exist_ok=True)
    conn=sqlite3.connect(DB_PATH,timeout=60);conn.row_factory=sqlite3.Row
    conn.execute('pragma busy_timeout=60000')
    conn.execute('pragma synchronous=normal')
    return conn


def init_db():
    conn=db();conn.execute('pragma journal_mode=wal')
    conn.executescript('''
    create table if not exists deployments(
      deployment_id text primary key,
      project_slug text not null,
      environment text not null,
      build_job_id text not null,
      plan_digest text not null,
      build_plan_digest text not null,
      config_revision integer not null,
      config_digest text not null,
      toolchain_digest text not null,
      archive_sha256 text not null,
      variables_digest text not null,
      status text not null,
      services_json text not null,
      routes_json text not null,
      error_json text not null default '{}',
      created_at integer not null,
      updated_at integer not null
    );
    create index if not exists idx_deployments_project on deployments(project_slug,environment,status,updated_at);
    create table if not exists runtime_states(
      project_slug text not null,
      environment text not null,
      deployment_id text not null,
      status text not null,
      config_revision integer not null,
      config_digest text not null,
      toolchain_digest text not null,
      build_environment_digest text not null,
      runtime_environment_digest text not null,
      environment_digest text not null,
      build_job_id text not null,
      variable_names_json text not null,
      updated_at integer not null,
      primary key(project_slug,environment)
    );
    create table if not exists compose_snapshots(
      snapshot_id text primary key,
      project_slug text not null,
      source_digest text not null,
      snapshot_digest text not null,
      source_commit text not null,
      edge_service text not null,
      edge_port integer not null,
      manifest_json text not null,
      status text not null,
      created_at integer not null
    );
    create index if not exists idx_compose_snapshots_project on compose_snapshots(project_slug,created_at desc);
    create table if not exists deployment_promotions(
      id integer primary key autoincrement,
      deployment_id text not null,
      project_slug text not null,
      from_environment text not null,
      to_environment text not null,
      snapshot_id text not null default '',
      container_identity_digest text not null,
      promoted_at integer not null
    );
    create index if not exists idx_deployment_promotions_deployment on deployment_promotions(deployment_id,promoted_at desc);
    ''')
    cols={row[1] for row in conn.execute('pragma table_info(deployments)')}
    if 'snapshot_id' not in cols:conn.execute("alter table deployments add column snapshot_id text not null default ''")
    conn.commit();conn.close();os.chmod(DB_PATH,0o600)


def run(command:list[str],timeout:int=90)->subprocess.CompletedProcess:
    safe=list(command);child_env=os.environ.copy();index=0
    while index<len(safe):
        if safe[index]=='--env' and index+1<len(safe) and '=' in str(safe[index+1]):
            name,value=str(safe[index+1]).split('=',1)
            if not ENV_NAME_RE.fullmatch(name):raise DeploymentError('invalid_environment_name','Nome de variável de ambiente inválido.')
            child_env[name]=value;safe[index+1]=name
        elif str(safe[index]).startswith('--env=') and '=' in str(safe[index])[6:]:
            name,value=str(safe[index])[6:].split('=',1)
            if not ENV_NAME_RE.fullmatch(name):raise DeploymentError('invalid_environment_name','Nome de variável de ambiente inválido.')
            child_env[name]=value;safe[index]='--env='+name
        index+=1
    if isinstance(command,list):command[:]=safe
    return subprocess.run(safe,text=True,stdout=subprocess.PIPE,stderr=subprocess.PIPE,timeout=timeout,env=child_env)

def docker(*args:str,timeout:int=90,check:bool=True)->subprocess.CompletedProcess:
    result=run(['docker',*args],timeout=timeout)
    if check and result.returncode:
        raise DeploymentError('docker_operation_failed','A operação Docker do deploy falhou.',502,{'operation':args[:3],'error':result.stderr[-500:]})
    return result


def docker_host_env(environment:dict[str,str],*args:str,timeout:int=60,check:bool=True)->subprocess.CompletedProcess:
    child=os.environ.copy();child.update({str(key):str(value) for key,value in environment.items()})
    result=subprocess.run(['docker',*args],text=True,stdout=subprocess.PIPE,stderr=subprocess.PIPE,timeout=timeout,env=child)
    if check and result.returncode:
        raise DeploymentError('docker_operation_failed','A operação Docker da dependência falhou.',502,{'operation':args[:3],'error':result.stderr[-500:]})
    return result


def inspect_image(image_id:str)->dict:
    result=docker('image','inspect',image_id,timeout=30)
    rows=json.loads(result.stdout)
    if not rows:raise DeploymentError('image_not_found','A imagem do build não existe no executor.',404)
    return rows[0]


def normalize_route(item:Any,index:int,services:set[str])->dict:
    if not isinstance(item,dict):raise DeploymentError('invalid_route','Cada rota deve ser um objeto.',detail={'index':index})
    prefix=str(item.get('pathPrefix') or '').strip();service=str(item.get('service') or '').strip();strip=bool(item.get('stripPrefix',False))
    if not prefix.startswith('/') or '..' in prefix or '//' in prefix or len(prefix)>128:
        raise DeploymentError('invalid_route_prefix','A rota deve começar com / e não pode conter .. ou //.',detail={'index':index})
    if len(prefix)>1:prefix=prefix.rstrip('/')
    if service not in services:raise DeploymentError('route_service_not_found','A rota aponta para serviço inexistente.',detail={'index':index,'service':service})
    return {'pathPrefix':prefix,'service':service,'stripPrefix':strip}


def normalize_variables(value:Any,services:set[str])->dict[str,dict[str,str]]:
    if not isinstance(value,dict):raise DeploymentError('invalid_variables','variables deve ser um objeto por serviço.')
    result={};global_values={}
    for service,raw in value.items():
        service=str(service)
        if (service!='' and service not in services) or not isinstance(raw,dict):raise DeploymentError('invalid_service_variables','Variáveis apontam para serviço inexistente.',detail={'service':service})
        if len(raw)>128:raise DeploymentError('variable_limit_exceeded','Cada escopo aceita até 128 variáveis.')
        normalized={}
        for name,item in raw.items():
            name=str(name)
            if not ENV_NAME_RE.fullmatch(name):raise DeploymentError('invalid_variable_name','Nome de variável inválido.',detail={'service':service,'name':name})
            text=str(item)
            if len(text)>16384 or '\x00' in text or '\n' in text or '\r' in text:raise DeploymentError('invalid_variable_value','Valor de variável incompatível.',detail={'service':service,'name':name})
            normalized[name]=text
        if service=='':global_values=normalized
        else:result[service]=normalized
    for service in services:
        merged=dict(global_values);merged.update(result.get(service) or {})
        if len(merged)>128:raise DeploymentError('variable_limit_exceeded','Cada serviço aceita até 128 variáveis efetivas.',detail={'service':service})
        result[service]=merged
    return result


def normalize_dependencies(value:Any,services:set[str],variables:dict[str,dict[str,str]])->list[dict]:
    if value is None:return []
    if not isinstance(value,list) or len(value)>8:raise DeploymentError('invalid_dependencies','dependencies deve conter até oito dependências.')
    result=[];names=set()
    for index,raw in enumerate(value):
        if not isinstance(raw,dict):raise DeploymentError('invalid_dependency','Dependência gerenciada inválida.',detail={'index':index})
        required={'kind','name','service','database','username','variableMap','persistent'}
        if set(raw)!=required:raise DeploymentError('invalid_dependency','Dependência gerenciada contém campos ausentes ou não reconhecidos.',detail={'index':index})
        kind=str(raw.get('kind') or '');name=str(raw.get('name') or '');service=str(raw.get('service') or '');database=str(raw.get('database') or '');username=str(raw.get('username') or '');mapping=raw.get('variableMap') or {}
        if kind!='mongodb':raise DeploymentError('dependency_kind_not_approved','Somente dependências homologadas podem entrar no deploy.',detail={'kind':kind})
        if raw.get('persistent') is not True:raise DeploymentError('dependency_must_be_persistent','Dependência de homologação/publicação deve ser persistente.',409,{'name':name})
        if not SERVICE_RE.fullmatch(name) or name in services or name in names:raise DeploymentError('invalid_dependency_name','Nome de dependência inválido ou colide com serviço.',detail={'name':name})
        if service not in services:raise DeploymentError('dependency_service_not_found','A dependência aponta para serviço inexistente.',detail={'service':service})
        if not re.fullmatch(r'[A-Za-z0-9][A-Za-z0-9_-]{0,62}',database):raise DeploymentError('invalid_dependency_database','Nome de banco gerenciado inválido.')
        if not re.fullmatch(r'[A-Za-z][A-Za-z0-9_-]{0,62}',username):raise DeploymentError('invalid_dependency_username','Usuário de banco gerenciado inválido.')
        if not isinstance(mapping,dict) or set(mapping)!=MONGODB_VARIABLE_KEYS:raise DeploymentError('invalid_dependency_variable_map','O binding MongoDB exige host, port, database, username e password.')
        normalized_map={str(role):str(var) for role,var in mapping.items()}
        if any(not ENV_NAME_RE.fullmatch(var) for var in normalized_map.values()) or len(set(normalized_map.values()))!=5:raise DeploymentError('invalid_dependency_variable_name','Bindings MongoDB possuem nomes inválidos ou duplicados.')
        target=variables.get(service) or {};password_name=normalized_map['password']
        if not str(target.get(password_name) or ''):raise DeploymentError('dependency_password_missing','A senha da dependência deve vir de secretRef resolvida.',409,{'name':name,'variable':password_name})
        generated={normalized_map[role] for role in ('host','port','database','username')};collisions=sorted(generated&set(target))
        if collisions:raise DeploymentError('dependency_variable_collision','Bindings gerados da dependência colidem com variáveis aprovadas.',409,{'name':name,'variables':collisions})
        names.add(name);result.append({'kind':'mongodb','name':name,'service':service,'database':database,'username':username,'variableMap':normalized_map,'persistent':True})
    return sorted(result,key=lambda item:item['name'])


def normalize_payload(payload:Any)->dict:
    if not isinstance(payload,dict):raise DeploymentError('invalid_request','A solicitação deve ser um objeto.',400)
    required={'deployment_id','project_slug','environment','build_job_id','deployment_plan_digest','build_plan_digest','config_revision','config_digest','toolchain_digest','archive_sha256','applications','routes','variables','variables_digest'}
    if not required.issubset(payload):raise DeploymentError('required_field_missing','Campos obrigatórios estão ausentes.',400,{'missing':sorted(required-set(payload))})
    deployment_id=str(payload.get('deployment_id') or '');slug=str(payload.get('project_slug') or '');environment=str(payload.get('environment') or '');build_job=str(payload.get('build_job_id') or '')
    plan=str(payload.get('deployment_plan_digest') or '').lower();build_plan=str(payload.get('build_plan_digest') or '').lower();config_revision=int(payload.get('config_revision') or 0);config_digest=str(payload.get('config_digest') or '').lower();toolchain_digest=str(payload.get('toolchain_digest') or '').lower();archive=str(payload.get('archive_sha256') or '').lower();variables_digest=str(payload.get('variables_digest') or '').lower()
    if not DEPLOYMENT_RE.fullmatch(deployment_id):raise DeploymentError('invalid_deployment_id','deployment_id é inválido.',400)
    if not SLUG_RE.fullmatch(slug):raise DeploymentError('invalid_project_slug','project_slug é inválido.',400)
    if environment not in ENVIRONMENTS:raise DeploymentError('invalid_environment','environment deve ser homologation ou production.',400)
    if not BUILD_RE.fullmatch(build_job):raise DeploymentError('invalid_build_job_id','build_job_id é inválido.',400)
    for name,value in {'deployment_plan_digest':plan,'build_plan_digest':build_plan,'config_digest':config_digest,'toolchain_digest':toolchain_digest,'archive_sha256':archive,'variables_digest':variables_digest}.items():
        if not SHA_RE.fullmatch(value):raise DeploymentError('invalid_digest',f'{name} é inválido.',400)
    if config_revision<1:raise DeploymentError('configuration_required','O deploy exige uma revisão aprovada.')
    applications=payload.get('applications')
    if not isinstance(applications,list) or not 1<=len(applications)<=MAX_SERVICES:raise DeploymentError('invalid_applications','applications deve conter entre 1 e 16 serviços.')
    normalized=[];names=set()
    for index,raw in enumerate(applications):
        if not isinstance(raw,dict):raise DeploymentError('invalid_application','Cada aplicação deve ser um objeto.',detail={'index':index})
        service=str(raw.get('service') or '');image=str(raw.get('image_id') or '');digest=str(raw.get('application_digest') or '').lower();port=int(raw.get('port') or 0);health=str(raw.get('healthcheck') or '/')
        if not SERVICE_RE.fullmatch(service) or service in names:raise DeploymentError('invalid_service_name','Nome de serviço inválido ou duplicado.',detail={'index':index})
        names.add(service)
        if not IMAGE_RE.fullmatch(image):raise DeploymentError('invalid_image_id','O deploy aceita somente imageId sha256.',detail={'service':service})
        if not SHA_RE.fullmatch(digest):raise DeploymentError('invalid_application_digest','application_digest é inválido.',detail={'service':service})
        if not 1024<=port<=65535:raise DeploymentError('invalid_container_port','A porta interna deve estar entre 1024 e 65535.',detail={'service':service})
        if not health.startswith('/') or '..' in health or len(health)>256:raise DeploymentError('invalid_healthcheck','healthcheck deve ser um caminho HTTP relativo.',detail={'service':service})
        normalized.append({'service':service,'image_id':image,'application_digest':digest,'port':port,'healthcheck':health})
    routes=payload.get('routes')
    if not isinstance(routes,list) or not routes:raise DeploymentError('routes_required','O deploy exige ao menos uma rota.')
    normalized_routes=[normalize_route(item,index,names) for index,item in enumerate(routes)]
    prefixes=[item['pathPrefix'] for item in normalized_routes]
    if len(prefixes)!=len(set(prefixes)) or '/' not in prefixes:raise DeploymentError('invalid_routes','Rotas duplicadas ou sem rota raiz.')
    raw_variables=payload.get('variables')
    if not isinstance(raw_variables,dict):raise DeploymentError('invalid_variables','variables deve ser um objeto por serviço.')
    calculated=hashlib.sha256(canonical(raw_variables)).hexdigest()
    if not hmac.compare_digest(calculated,variables_digest):raise DeploymentError('variables_digest_mismatch','As variáveis mudaram após a aprovação.',409)
    variables=normalize_variables(raw_variables,names)
    dependencies=normalize_dependencies(payload.get('dependencies'),names,variables)
    return {'deployment_id':deployment_id,'project_slug':slug,'environment':environment,'build_job_id':build_job,'deployment_plan_digest':plan,'build_plan_digest':build_plan,'config_revision':config_revision,'config_digest':config_digest,'toolchain_digest':toolchain_digest,'archive_sha256':archive,'applications':normalized,'routes':sorted(normalized_routes,key=lambda x:len(x['pathPrefix']),reverse=True),'dependencies':dependencies,'variables':variables,'variables_digest':variables_digest}


def validate_image_labels(request:dict,app:dict)->dict:
    data=inspect_image(app['image_id']);config=data.get('Config') or {};labels=config.get('Labels') or {}
    expected={'org.cloudiff.kind':'application','org.cloudiff.project':request['project_slug'],'org.cloudiff.service':app['service'],'org.cloudiff.config-revision':str(request['config_revision']),'org.cloudiff.config-digest':request['config_digest'],'org.cloudiff.toolchain-digest':request['toolchain_digest'],'org.cloudiff.archive-sha256':request['archive_sha256'],'org.cloudiff.application-digest':app['application_digest']}
    mismatch={key:{'expected':value,'actual':labels.get(key)} for key,value in expected.items() if str(labels.get(key) or '')!=str(value)}
    if mismatch:raise DeploymentError('image_label_mismatch','A imagem não corresponde ao projeto, revisão ou archive aprovados.',409,{'service':app['service'],'mismatch':mismatch})
    user=str(config.get('User') or '')
    if user in {'','0','root','0:0'}:raise DeploymentError('image_user_policy_failed','A imagem não pode executar como root.',409,{'service':app['service'],'user':user})
    return {'image_id':data.get('Id'),'user':user,'labels':expected}


def network_name(deployment_id:str)->str:return 'cloudif-'+deployment_id.replace('_','-')
def egress_network_name(deployment_id:str)->str:return network_name(deployment_id)+'-egress'
def container_name(deployment_id:str,service:str)->str:return 'cloudif-'+deployment_id.replace('_','-')+'-'+service


def managed_dependency_container_name(project_slug:str,environment:str,name:str)->str:
    return 'cloudif-managed-'+project_slug+'-'+environment+'-'+name


def managed_dependency_volume_name(project_slug:str,environment:str,name:str)->str:
    return 'cloudif-data-'+project_slug+'-'+environment+'-'+name


def wait_mongodb(container:str,deadline:float)->None:
    command=['exec',container,'/usr/bin/mongo','--quiet','--host','127.0.0.1','--port','27017','--eval','db.runCommand({ping:1}).ok']
    last='not-ready'
    while time.time()<deadline:
        result=docker(*command,timeout=10,check=False)
        if result.returncode==0 and '1' in result.stdout:return
        last=(result.stderr or result.stdout)[-200:];time.sleep(1)
    raise DeploymentError('dependency_healthcheck_failed','MongoDB gerenciado não ficou pronto.',409,{'kind':'mongodb','status':last})


def _mongo_auth(container:str,database:str,username:str,password:str)->None:
    script="const d=db.getSiblingDB(_getEnv('CLOUDIF_MONGO_DATABASE'));if(!d.auth(_getEnv('CLOUDIF_MONGO_USER'),_getEnv('CLOUDIF_MONGO_PASSWORD')))throw new Error('application auth failed');if(d.runCommand({ping:1}).ok!==1)throw new Error('ping failed');"
    result=docker_host_env({'CLOUDIF_MONGO_DATABASE':database,'CLOUDIF_MONGO_USER':username,'CLOUDIF_MONGO_PASSWORD':password},'exec','--env','CLOUDIF_MONGO_DATABASE','--env','CLOUDIF_MONGO_USER','--env','CLOUDIF_MONGO_PASSWORD',container,'/usr/bin/mongo','--quiet','--host','127.0.0.1','--port','27017','--eval',script,timeout=30,check=False)
    if result.returncode:raise DeploymentError('dependency_credentials_mismatch','A credencial aprovada não autentica no MongoDB persistente.',409,{'kind':'mongodb','database':database,'username':username})


def ensure_mongodb_dependency(request:dict,network:str,dependency:dict)->tuple[dict,dict[str,str]]:
    data=inspect_image(MONGODB_IMAGE_REF);config=data.get('Config') or {}
    if str(data.get('Id') or '')!=MONGODB_IMAGE_ID or str(config.get('User') or '')!='65532':raise DeploymentError('dependency_image_validation_failed','MongoDB gerenciado diverge da imagem homologada.',409)
    container=managed_dependency_container_name(request['project_slug'],request['environment'],dependency['name']);volume=managed_dependency_volume_name(request['project_slug'],request['environment'],dependency['name'])
    expected_labels={'org.cloudiff.managed-dependency':'mongodb','org.cloudiff.project':request['project_slug'],'org.cloudiff.environment':request['environment'],'org.cloudiff.dependency':dependency['name'],'org.cloudiff.database':dependency['database'],'org.cloudiff.username':dependency['username']}
    volume_result=docker('volume','inspect',volume,timeout=30,check=False);created_volume=volume_result.returncode!=0
    if created_volume:
        args=['volume','create']
        for key,value in expected_labels.items():args.extend(['--label',key+'='+value])
        args.append(volume);docker(*args,timeout=30)
    else:
        rows=json.loads(volume_result.stdout or '[]');labels=((rows[0] if rows else {}).get('Labels') or {})
        mismatch={key:{'expected':value,'actual':labels.get(key)} for key,value in expected_labels.items() if str(labels.get(key) or '')!=value}
        if mismatch:raise DeploymentError('dependency_volume_mismatch','Volume persistente não corresponde ao projeto/ambiente aprovados.',409,{'name':dependency['name'],'mismatch':mismatch})
    inspect=docker('inspect',container,timeout=30,check=False);created_container=inspect.returncode!=0
    if created_container:
        command=['run','-d','--name',container,'--user','65532:65532','--network',network,'--network-alias',dependency['name'],'--restart','unless-stopped','--read-only','--tmpfs','/tmp:rw,noexec,nosuid,size=32m,uid=65532,gid=65532,mode=1777','--mount',f'type=volume,src={volume},dst=/data/db','--cap-drop','ALL','--security-opt','no-new-privileges','--pids-limit','256','--memory',MONGODB_MEMORY_LIMIT,'--cpus','0.5']
        for key,value in expected_labels.items():command.extend(['--label',key+'='+value])
        command.extend([MONGODB_IMAGE_REF,'--auth','--bind_ip_all','--port','27017','--dbpath','/data/db','--quiet'])
        container_id=docker(*command,timeout=120).stdout.strip()
    else:
        rows=json.loads(inspect.stdout or '[]');row=rows[0] if rows else {};labels=(row.get('Config') or {}).get('Labels') or {};mismatch={key:{'expected':value,'actual':labels.get(key)} for key,value in expected_labels.items() if str(labels.get(key) or '')!=value}
        mounts=row.get('Mounts') or [];volume_ok=any(item.get('Type')=='volume' and item.get('Name')==volume and item.get('Destination')=='/data/db' for item in mounts)
        if str(row.get('Image') or '')!=MONGODB_IMAGE_ID or mismatch or not volume_ok:raise DeploymentError('dependency_container_mismatch','Container MongoDB persistente diverge do contrato aprovado.',409,{'name':dependency['name'],'labelsMismatch':mismatch,'volumeMatch':volume_ok})
        container_id=str(row.get('Id') or '')
        if not bool((row.get('State') or {}).get('Running')):docker('start',container,timeout=60)
        networks=((row.get('NetworkSettings') or {}).get('Networks') or {})
        if network not in networks:docker('network','connect','--alias',dependency['name'],network,container,timeout=30)
    wait_mongodb(container,time.time()+60)
    password_name=dependency['variableMap']['password'];password=str(request['variables'][dependency['service']][password_name])
    if created_volume:
        admin_password=secrets.token_urlsafe(48)
        create_admin="db.getSiblingDB('admin').createUser({user:'cloudif_admin',pwd:_getEnv('CLOUDIF_MONGO_ADMIN_PASSWORD'),roles:[{role:'userAdminAnyDatabase',db:'admin'}]});"
        try:
            docker_host_env({'CLOUDIF_MONGO_ADMIN_PASSWORD':admin_password},'exec','--env','CLOUDIF_MONGO_ADMIN_PASSWORD',container,'/usr/bin/mongo','--quiet','--host','127.0.0.1','--port','27017','--eval',create_admin,timeout=30)
            create_user="const a=db.getSiblingDB('admin');if(!a.auth('cloudif_admin',_getEnv('CLOUDIF_MONGO_ADMIN_PASSWORD')))throw new Error('admin auth failed');db.getSiblingDB(_getEnv('CLOUDIF_MONGO_DATABASE')).createUser({user:_getEnv('CLOUDIF_MONGO_USER'),pwd:_getEnv('CLOUDIF_MONGO_PASSWORD'),roles:[{role:'readWrite',db:_getEnv('CLOUDIF_MONGO_DATABASE')}]});"
            docker_host_env({'CLOUDIF_MONGO_ADMIN_PASSWORD':admin_password,'CLOUDIF_MONGO_DATABASE':dependency['database'],'CLOUDIF_MONGO_USER':dependency['username'],'CLOUDIF_MONGO_PASSWORD':password},'exec','--env','CLOUDIF_MONGO_ADMIN_PASSWORD','--env','CLOUDIF_MONGO_DATABASE','--env','CLOUDIF_MONGO_USER','--env','CLOUDIF_MONGO_PASSWORD',container,'/usr/bin/mongo','--quiet','--host','127.0.0.1','--port','27017','--eval',create_user,timeout=30)
        finally:admin_password=''
    _mongo_auth(container,dependency['database'],dependency['username'],password)
    mapping=dependency['variableMap'];bindings={mapping['host']:dependency['name'],mapping['port']:'27017',mapping['database']:dependency['database'],mapping['username']:dependency['username']}
    safe={'kind':'mongodb','name':dependency['name'],'service':dependency['service'],'database':dependency['database'],'username':dependency['username'],'image_id':MONGODB_IMAGE_ID,'container_name':container,'container_id':container_id,'volume_name':volume,'user':'65532','port':27017,'published_ports':[],'persistent':True,'variable_names':sorted(mapping.values()),'created_container':created_container,'created_volume':created_volume}
    return safe,bindings


def publication_bridge_name(public_number:int,stage:str,number:int)->str:
    if not (1<=int(public_number)<=999999999 and 1<=int(number)<=999999):raise DeploymentError('invalid_publication_number','Número de publicação inválido.',400)
    stage=str(stage or '').strip().lower()
    if stage=='homologation':return f'cloudif-p{int(public_number)}-d{int(number)}-web'
    if stage=='publication':return f'cloudif-p{int(public_number)}-p{int(number)}-publication-web'
    raise DeploymentError('invalid_publication_stage','Estágio de publicação inválido.',400)


def _publication_bridge_config(status:dict,runtime_host:str='',expected_project:str='',expected_deployment:str='')->str:
    services={str(item.get('service') or ''):(int(item.get('port') or 0),str(item.get('container_name') or '')) for item in status.get('services') or []}
    routes=status.get('routes') or []
    if not services or not routes:raise DeploymentError('publication_bridge_contract_invalid','Deploy sem serviços ou rotas para publicação.',409)
    lines=['pid /tmp/nginx.pid;','worker_processes 1;','events { worker_connections 256; }','http {','  access_log off;','  error_log /dev/stderr warn;','  client_body_temp_path /tmp/client_temp;','  proxy_temp_path /tmp/proxy_temp;','  fastcgi_temp_path /tmp/fastcgi_temp;','  uwsgi_temp_path /tmp/uwsgi_temp;','  scgi_temp_path /tmp/scgi_temp;','  client_max_body_size 16m;','  server {','    listen 80;','    location = /__cloudif_bridge_health { default_type application/json; return 200 \'{"ok":true,"service":"cloudif-publication-bridge"}\'; }']
    host_value=runtime_host if runtime_host else '$host';forwarded_host_value=runtime_host if runtime_host else '$host'
    common=['      proxy_http_version 1.1;',f'      proxy_set_header Host {host_value};','      proxy_set_header X-Real-IP $remote_addr;','      proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;','      proxy_set_header X-Forwarded-Proto $http_x_forwarded_proto;',f'      proxy_set_header X-Forwarded-Host {forwarded_host_value};','      proxy_set_header Upgrade $http_upgrade;','      proxy_set_header Connection "upgrade";']
    for route in sorted(routes,key=lambda item:len(str(item.get('pathPrefix') or '')),reverse=True):
        prefix=str(route.get('pathPrefix') or '');service=str(route.get('service') or '');strip=bool(route.get('stripPrefix',False));port,backend=services.get(service,(0,''))
        if not prefix.startswith('/') or service not in services or port<1 or port>65535:raise DeploymentError('publication_bridge_route_invalid','Rota de publicação inválida.',409)
        if backend==service or not re.fullmatch(r'[A-Za-z0-9][A-Za-z0-9_.-]{0,126}',backend):
            raise DeploymentError('publication_bridge_backend_invalid','Destino exclusivo do serviço não foi comprovado.',409)
        if expected_deployment and backend!=container_name(expected_deployment,service):
            raise DeploymentError('publication_bridge_backend_invalid','Destino não pertence ao deployment selecionado.',409)
        target=f'http://{backend}:{port}'
        if prefix=='/':
            lines.append('    location / {');lines.extend(common);lines.append(f'      proxy_pass {target};');lines.append('    }');continue
        exact=prefix.rstrip('/');lines.append(f'    location = {exact} {{');lines.extend(common);lines.append(f'      proxy_pass {target}/;' if strip else f'      proxy_pass {target};');lines.append('    }')
        lines.append(f'    location ^~ {exact}/ {{');lines.extend(common);lines.append(f'      proxy_pass {target}/;' if strip else f'      proxy_pass {target};');lines.append('    }')
    lines.extend(['  }','}']);return '\n'.join(lines)+'\n'


def _reconcile_existing_bridge_config(name:str,config:Path,desired:str,running:bool)->bool:
    # Single-file bind mount: keep the inode; ownership/image already checked by the caller.
    if not config.is_file() or config.is_symlink():
        raise DeploymentError('publication_bridge_config_missing','Configuração existente não comprovada.',409)
    with config.open('r+b') as stream:
        fcntl.flock(stream,fcntl.LOCK_EX)
        before=stream.read();after=desired.encode('utf-8')
        if before==after:return False
        if not running:
            raise DeploymentError('publication_bridge_config_offline','Reconciliação offline exige manutenção autorizada.',409)
        def write(data):
            stream.seek(0);stream.write(data);stream.truncate();stream.flush();os.fsync(stream.fileno())
        def reload():
            docker('exec',name,'nginx','-t',timeout=15)
            docker('exec',name,'nginx','-s','reload',timeout=15)
        try:
            write(after);reload()
        except Exception:
            write(before)
            try:reload()
            except Exception as exc:
                raise DeploymentError('publication_bridge_rollback_failed','Rollback requer intervenção do operador.',503) from exc
            raise
        return True


def ensure_publication_bridge(payload:Any)->dict:
    allowed={'project_slug','deployment_id','public_number','stage','number','runtime_host'}
    if not isinstance(payload,dict) or not set(payload).issubset(allowed) or not {'project_slug','deployment_id','public_number','stage','number'}.issubset(payload):raise DeploymentError('invalid_publication_bridge_request','Pedido de bridge inválido.',400)
    slug=str(payload.get('project_slug') or '').strip().lower();deployment_id=str(payload.get('deployment_id') or '');stage=str(payload.get('stage') or '').strip().lower();public_number=int(payload.get('public_number') or 0);number=int(payload.get('number') or 0);runtime_host=str(payload.get('runtime_host') or '').strip().lower()
    if not SLUG_RE.fullmatch(slug) or not DEPLOYMENT_RE.fullmatch(deployment_id):raise DeploymentError('invalid_publication_bridge_request','Pedido de bridge inválido.',400)
    if runtime_host and (stage!='publication' or runtime_host!=f'{public_number}.cloudiff.duckdns.org'):raise DeploymentError('invalid_publication_runtime_host','Host interno do bridge inválido.',400)
    status=status_deployment(deployment_id)
    expected_environment='homologation' if stage=='homologation' else 'production' if stage=='publication' else ''
    if status.get('status')!='running' or status.get('project_slug')!=slug or status.get('environment')!=expected_environment:raise DeploymentError('publication_bridge_deployment_mismatch','Deploy não corresponde ao estágio de publicação.',409)
    image=inspect_image(PUBLICATION_BRIDGE_IMAGE_REF)
    if str(image.get('Id') or '')!=PUBLICATION_BRIDGE_IMAGE_ID:raise DeploymentError('publication_bridge_image_mismatch','Imagem do bridge diverge do digest homologado.',409)
    name=publication_bridge_name(public_number,stage,number);network=network_name(deployment_id);root=PUBLICATION_BRIDGE_ROOT/name;config=root/'nginx.conf';root.mkdir(parents=True,exist_ok=True);desired=_publication_bridge_config(status,runtime_host,slug,deployment_id)
    labels={'org.cloudiff.publication-bridge':'true','org.cloudiff.project':slug,'org.cloudiff.deployment':deployment_id,'org.cloudiff.public-number':str(public_number),'org.cloudiff.stage':stage,'org.cloudiff.stage-number':str(number),'org.cloudiff.runtime-host':runtime_host}
    existing=docker('inspect',name,timeout=30,check=False)
    if existing.returncode==0:
        row=(json.loads(existing.stdout or '[]') or [{}])[0];current=(row.get('Config') or {}).get('Labels') or {}
        if any(str(current.get(k) or '')!=v for k,v in labels.items()) or str(row.get('Image') or '')!=PUBLICATION_BRIDGE_IMAGE_ID:raise DeploymentError('publication_bridge_conflict','Bridge existente diverge do deployment aprovado.',409)
        running=bool((row.get('State') or {}).get('Running'))
        if running:
            _reconcile_existing_bridge_config(name,config,desired,running)
            return {'ok':True,'bridge':name,'deployment_id':deployment_id,'public_number':public_number,'stage':stage,'number':number,'image_id':PUBLICATION_BRIDGE_IMAGE_ID,'published_ports':[],'read_only':True,'user':'101:101','capabilities':['NET_BIND_SERVICE'],'idempotent':True,'recreated':False}
        if config.is_file() and not config.is_symlink() and config.read_text(errors='ignore')==desired:
            docker('start',name,timeout=30)
            return {'ok':True,'bridge':name,'deployment_id':deployment_id,'public_number':public_number,'stage':stage,'number':number,'image_id':PUBLICATION_BRIDGE_IMAGE_ID,'published_ports':[],'read_only':True,'user':'101:101','capabilities':['NET_BIND_SERVICE'],'idempotent':True,'recreated':False}
        docker('rm','-f',name,timeout=60)
    config.write_text(desired);os.chmod(config,0o644)
    command=['run','-d','--name',name,'--user','101:101','--read-only','--tmpfs','/tmp:rw,noexec,nosuid,size=32m,uid=101,gid=101,mode=1777','--cap-drop','ALL','--cap-add','NET_BIND_SERVICE','--security-opt','no-new-privileges','--pids-limit','128','--memory','128m','--cpus','0.25','--restart','unless-stopped','--network',network]
    for k,v in labels.items():command.extend(['--label',k+'='+v])
    command.extend(['--mount',f'type=bind,src={config},dst=/etc/nginx/nginx.conf,readonly',PUBLICATION_BRIDGE_IMAGE_REF]);docker(*command,timeout=60)
    docker('network','connect','--alias',name,PUBLICATION_NETWORK,name,timeout=30)
    deadline=time.time()+30
    while time.time()<deadline:
        probe=docker('exec',name,'wget','-qO-','http://127.0.0.1/__cloudif_bridge_health',timeout=5,check=False)
        if probe.returncode==0 and '"ok":true' in probe.stdout:break
        time.sleep(.5)
    else:docker('rm','-f',name,timeout=30,check=False);raise DeploymentError('publication_bridge_health_failed','Bridge de publicação não ficou saudável.',409)
    return {'ok':True,'bridge':name,'deployment_id':deployment_id,'public_number':public_number,'stage':stage,'number':number,'image_id':PUBLICATION_BRIDGE_IMAGE_ID,'published_ports':[],'read_only':True,'user':'101:101','capabilities':['NET_BIND_SERVICE'],'idempotent':False}


def _preview_bridge_config_mount(row:dict,root:Path)->Path:
    matches=[item for item in row.get('Mounts') or [] if item.get('Destination')=='/etc/nginx/nginx.conf']
    if len(matches)!=1 or matches[0].get('RW') is not False or matches[0].get('Type')!='bind':
        raise DeploymentError('source_preview_bridge_mount_invalid','Mount da bridge não comprovado.',409)
    path=Path(str(matches[0].get('Source') or ''))
    if path.parent.resolve()!=root.resolve() or path.is_symlink() or not path.is_file():
        raise DeploymentError('source_preview_bridge_mount_invalid','Arquivo da bridge fora da raiz esperada.',409)
    return path


def ensure_source_preview_bridge(payload:Any)->dict:
    if not isinstance(payload,dict) or set(payload)!={'project_slug','public_number','generation'}:raise DeploymentError('invalid_source_preview_bridge_request','Pedido de bridge W1 inválido.',400)
    slug=str(payload.get('project_slug') or '').strip().lower();public_number=int(payload.get('public_number') or 0);generation=int(payload.get('generation') or 0)
    if not SLUG_RE.fullmatch(slug) or not (1<=public_number<=999999999 and 1<=generation<=999999):raise DeploymentError('invalid_source_preview_bridge_request','Pedido de bridge W1 inválido.',400)
    source=compose_source_state(slug);project,_,_,rows=_compose_source_rows(slug);edge_service=str(source.get('edge_service') or '');edge_port=int(source.get('edge_port') or 0)
    edge_row=next((row for row in rows if str((((row.get('Config') or {}).get('Labels') or {}).get('com.docker.compose.service')) or '')==edge_service),None)
    if not edge_row:raise DeploymentError('compose_public_edge_missing','Serviço público do Compose não foi localizado.',409)
    networks=((edge_row.get('NetworkSettings') or {}).get('Networks') or {});project_networks=[];non_public=[]
    for network_name_source in sorted(networks):
        if network_name_source==PUBLICATION_NETWORK:continue
        non_public.append(network_name_source);nrows=_json_rows(docker('network','inspect',network_name_source,timeout=30,check=False));labels=(nrows[0].get('Labels') or {}) if nrows else {}
        if str(labels.get('com.docker.compose.project') or '')==project:project_networks.append(network_name_source)
    if len(project_networks)==1:source_network=project_networks[0]
    elif not project_networks and len(non_public)==1:source_network=non_public[0]
    elif not non_public and PUBLICATION_NETWORK in networks:source_network=PUBLICATION_NETWORK
    else:raise DeploymentError('compose_source_network_ambiguous','Não foi possível determinar uma única rede privada para o serviço web do Compose.',409,{'networks':sorted(networks)})
    image=inspect_image(PUBLICATION_BRIDGE_IMAGE_REF)
    if str(image.get('Id') or '')!=PUBLICATION_BRIDGE_IMAGE_ID:raise DeploymentError('publication_bridge_image_mismatch','Imagem do bridge diverge do digest homologado.',409)
    name=f'cloudif-p{public_number}-w{generation}-preview-web';root=PUBLICATION_BRIDGE_ROOT/name;config=root/'nginx.conf';root.mkdir(parents=True,exist_ok=True)
    edge_name=str(edge_row.get('Name') or '').lstrip('/')
    desired=_publication_bridge_config({'services':[{'service':edge_service,'port':edge_port,'container_name':edge_name}],'routes':[{'pathPrefix':'/','service':edge_service,'stripPrefix':False}]})
    labels={'org.cloudiff.source-preview-bridge':'true','org.cloudiff.project':slug,'org.cloudiff.public-number':str(public_number),'org.cloudiff.stage':'preview','org.cloudiff.stage-number':str(generation),'org.cloudiff.source-digest':str(source.get('source_digest') or '')}
    existing=docker('inspect',name,timeout=30,check=False);legacy=False
    if existing.returncode==0:
        row=(json.loads(existing.stdout or '[]') or [{}])[0];current=(row.get('Config') or {}).get('Labels') or {}
        same_bridge=current.get('org.cloudiff.source-preview-bridge')=='true' and current.get('org.cloudiff.project')==slug
        legacy=current.get('cloudif.project')==slug and str(current.get('cloudif.public-number') or '')==str(public_number) and current.get('cloudif.stage')=='preview' and str(current.get('cloudif.stage-number') or '')==str(generation)
        if same_bridge and all(str(current.get(k) or '')==v for k,v in labels.items()) and bool((row.get('State') or {}).get('Running')):
            mounted=_preview_bridge_config_mount(row,root)
            _reconcile_existing_bridge_config(name,mounted,desired,True)
            return {'ok':True,'bridge':name,'project_slug':slug,'public_number':public_number,'generation':generation,'source_digest':source['source_digest'],'edge_service':edge_service,'edge_port':edge_port,'source_network':source_network,'idempotent':True,'migratedLegacyPreview':False,'secretValuesIncluded':False}
        if not same_bridge and not legacy:raise DeploymentError('source_preview_bridge_conflict','O alias W1 já pertence a outro runtime.',409)
    config.write_text(desired);os.chmod(config,0o644)
    candidate=name+'-candidate-'+str(source.get('source_digest') or '')[:8]
    docker('rm','-f',candidate,timeout=30,check=False)
    command=['run','-d','--name',candidate,'--user','101:101','--read-only','--tmpfs','/tmp:rw,noexec,nosuid,size=32m,uid=101,gid=101,mode=1777','--cap-drop','ALL','--cap-add','NET_BIND_SERVICE','--security-opt','no-new-privileges','--pids-limit','128','--memory','128m','--cpus','0.25','--restart','unless-stopped','--network',source_network]
    for k,v in labels.items():command.extend(['--label',k+'='+v])
    command.extend(['--mount',f'type=bind,src={config},dst=/etc/nginx/nginx.conf,readonly',PUBLICATION_BRIDGE_IMAGE_REF]);docker(*command,timeout=60)
    deadline=time.time()+45
    while time.time()<deadline:
        health=docker('exec',candidate,'wget','-qO-','http://127.0.0.1/__cloudif_bridge_health',timeout=5,check=False)
        upstream=docker('exec',candidate,'wget','-qO-','--timeout=5',f'http://{edge_name}:{edge_port}/',timeout=8,check=False)
        if health.returncode==0 and '"ok":true' in health.stdout and upstream.returncode==0:break
        time.sleep(.5)
    else:docker('rm','-f',candidate,timeout=30,check=False);raise DeploymentError('source_preview_bridge_health_failed','Bridge W1 não conseguiu alcançar o serviço web do Compose.',409)
    backup='';migrated=existing.returncode==0
    try:
        if existing.returncode==0:
            backup=name+'-rollback-'+secrets.token_hex(4);docker('stop',name,timeout=30,check=False);docker('rename',name,backup,timeout=30)
        docker('rename',candidate,name,timeout=30)
        if source_network==PUBLICATION_NETWORK:
            docker('network','disconnect','-f',PUBLICATION_NETWORK,name,timeout=30,check=False);docker('network','connect','--alias',name,PUBLICATION_NETWORK,name,timeout=30)
        else:docker('network','connect','--alias',name,PUBLICATION_NETWORK,name,timeout=30)
        health=docker('exec',name,'wget','-qO-','http://127.0.0.1/__cloudif_bridge_health',timeout=8,check=False)
        if health.returncode!=0 or '"ok":true' not in health.stdout:raise DeploymentError('source_preview_bridge_health_failed','Bridge W1 não ficou saudável após ativação.',409)
        if backup:docker('rm','-f',backup,timeout=30,check=False)
    except Exception:
        docker('rm','-f',name,timeout=30,check=False);docker('rm','-f',candidate,timeout=30,check=False)
        if backup:
            docker('rename',backup,name,timeout=30,check=False);docker('start',name,timeout=30,check=False)
        raise
    return {'ok':True,'bridge':name,'project_slug':slug,'public_number':public_number,'generation':generation,'source_digest':source['source_digest'],'edge_service':edge_service,'edge_port':edge_port,'source_network':source_network,'idempotent':False,'migratedLegacyPreview':bool(legacy),'replacedPreviousBridge':bool(migrated and not legacy),'secretValuesIncluded':False}



def activate_publication_bridge(payload:Any)->dict:
    if not isinstance(payload,dict) or set(payload)!={'project_slug','public_number','publication_number'}:raise DeploymentError('invalid_publication_activation_request','Pedido de ativação inválido.',400)
    slug=str(payload.get('project_slug') or '').strip().lower();public_number=int(payload.get('public_number') or 0);number=int(payload.get('publication_number') or 0);target=publication_bridge_name(public_number,'publication',number);alias=f'cloudif-p{public_number}-active-web'
    if not SLUG_RE.fullmatch(slug):raise DeploymentError('invalid_project_slug','Projeto inválido.',400)
    raw=docker('inspect',target,timeout=30,check=False)
    if raw.returncode:raise DeploymentError('publication_bridge_not_found','Bridge de publicação não encontrado.',404)
    row=(json.loads(raw.stdout or '[]') or [{}])[0];labels=(row.get('Config') or {}).get('Labels') or {}
    if labels.get('org.cloudiff.publication-bridge')!='true' or labels.get('org.cloudiff.project')!=slug:raise DeploymentError('publication_bridge_mismatch','Bridge não pertence ao projeto.',409)
    network_rows=_json_rows(docker('network','inspect',PUBLICATION_NETWORK,timeout=30))
    members=((network_rows[0] if network_rows else {}).get('Containers') or {})
    names=sorted({str(item.get('Name') or '') for item in members.values() if str(item.get('Name') or '')})
    holders=[]
    for name in names:
        item=(json.loads(docker('inspect',name).stdout or '[]') or [{}])[0];networks=((item.get('NetworkSettings') or {}).get('Networks') or {});pub=networks.get(PUBLICATION_NETWORK) or {};aliases=[str(value) for value in (pub.get('Aliases') or []) if str(value)]
        if alias not in aliases and name!=target:continue
        holders.append(name)
        preserved=[]
        for value in aliases:
            if value==alias or re.fullmatch(r'[a-f0-9]{12,64}',value):continue
            if value not in preserved:preserved.append(value)
        if name not in preserved:preserved.insert(0,name)
        docker('network','disconnect','-f',PUBLICATION_NETWORK,name,timeout=30,check=False)
        args=['network','connect']
        for value in preserved:args.extend(['--alias',value])
        if name==target:args.extend(['--alias',alias])
        args.extend([PUBLICATION_NETWORK,name]);docker(*args,timeout=30)
    target_row=(json.loads(docker('inspect',target).stdout or '[]') or [{}])[0];target_aliases=((((target_row.get('NetworkSettings') or {}).get('Networks') or {}).get(PUBLICATION_NETWORK) or {}).get('Aliases') or [])
    if alias not in target_aliases:raise DeploymentError('publication_activation_alias_missing','Alias estável não foi aplicado ao bridge canônico.',502)
    duplicate_holders=[]
    network_rows=_json_rows(docker('network','inspect',PUBLICATION_NETWORK,timeout=30));members=((network_rows[0] if network_rows else {}).get('Containers') or {})
    for name in sorted({str(item.get('Name') or '') for item in members.values() if str(item.get('Name') or '')}):
        item=(json.loads(docker('inspect',name).stdout or '[]') or [{}])[0];pub=(((item.get('NetworkSettings') or {}).get('Networks') or {}).get(PUBLICATION_NETWORK) or {})
        if alias in (pub.get('Aliases') or []):duplicate_holders.append(name)
    if duplicate_holders!=[target]:raise DeploymentError('publication_activation_alias_conflict','Alias estável permaneceu associado a mais de um runtime.',502,{'holders':duplicate_holders})
    return {'ok':True,'project_slug':slug,'public_number':public_number,'publication_number':number,'bridge':target,'active_alias':alias,'previous_alias_holders':[name for name in holders if name!=target],'secretValuesIncluded':False}


def _json_rows(result:subprocess.CompletedProcess)->list[dict]:
    try:value=json.loads(result.stdout or '[]')
    except Exception:raise DeploymentError('docker_response_invalid','Resposta Docker inválida.',502)
    return value if isinstance(value,list) else []


def _sha_file(path:Path)->str:
    h=hashlib.sha256()
    with path.open('rb') as handle:
        while True:
            chunk=handle.read(1024*1024)
            if not chunk:break
            h.update(chunk)
    return h.hexdigest()


def _path_size(path:Path)->int:
    if path.is_file() or path.is_symlink():return int(path.lstat().st_size)
    result=subprocess.run(['du','-sb','--',str(path)],text=True,stdout=subprocess.PIPE,stderr=subprocess.PIPE,timeout=120)
    if result.returncode:raise DeploymentError('compose_snapshot_size_failed','Não foi possível medir a origem do snapshot.',502,{'path':str(path)})
    try:return int(result.stdout.split()[0])
    except Exception:raise DeploymentError('compose_snapshot_size_failed','Tamanho do snapshot inválido.',502,{'path':str(path)})


def _export_rootfs(container:str,target:Path)->None:
    target.parent.mkdir(parents=True,exist_ok=True)
    result=docker('export','--output',str(target),container,timeout=1200,check=False)
    if result.returncode:raise DeploymentError('compose_rootfs_export_failed','Não foi possível congelar o root filesystem do serviço Compose.',502,{'container':container,'error':result.stderr[-400:]})
    os.chmod(target,0o600)


def _compress_rootfs(archive:Path)->Path:
    result=subprocess.run(['gzip','-1n','-f',str(archive)],text=True,stdout=subprocess.PIPE,stderr=subprocess.PIPE,timeout=1200)
    generated=Path(str(archive)+'.gz')
    if result.returncode or not generated.is_file():raise DeploymentError('compose_rootfs_compress_failed','Não foi possível comprimir o root filesystem congelado.',502,{'archive':archive.name,'error':result.stderr[-400:]})
    os.chmod(generated,0o600);return generated


def _snapshot_rootfs_image(snapshot_id:str,service:str,archive:Path,expected_sha256:str)->tuple[str,str]:
    if not COMPOSE_SNAPSHOT_RE.fullmatch(snapshot_id) or not SERVICE_RE.fullmatch(service) or not SHA_RE.fullmatch(expected_sha256):raise DeploymentError('compose_snapshot_image_identity_invalid','Identidade do rootfs do snapshot é inválida.',409)
    if not archive.is_file() or not hmac.compare_digest(_sha_file(archive),expected_sha256):raise DeploymentError('compose_snapshot_rootfs_digest_mismatch','Root filesystem do snapshot não confere.',409,{'service':service})
    tag=f'cloudif/compose-snapshot:{snapshot_id}-{service}'
    inspected=docker('image','inspect',tag,timeout=30,check=False)
    if inspected.returncode==0:
        rows=_json_rows(inspected);row=rows[0] if rows else {};labels=(row.get('Config') or {}).get('Labels') or {}
        if labels.get('org.cloudiff.snapshot')!=snapshot_id or labels.get('org.cloudiff.rootfs-sha256')!=expected_sha256:raise DeploymentError('compose_snapshot_image_conflict','Imagem local do snapshot diverge do artefato congelado.',409,{'service':service})
        return str(row.get('Id') or ''),tag
    change_snapshot=f'LABEL org.cloudiff.snapshot={snapshot_id}';change_digest=f'LABEL org.cloudiff.rootfs-sha256={expected_sha256}';change_service=f'LABEL org.cloudiff.service={service}'
    command=['docker','import','--change',change_snapshot,'--change',change_digest,'--change',change_service,str(archive),tag]
    process=subprocess.Popen(command,text=True,stdout=subprocess.PIPE,stderr=subprocess.PIPE,env=os.environ.copy())
    deadline=time.time()+1200;row={}
    try:
        while True:
            inspected=docker('image','inspect',tag,timeout=30,check=False)
            if inspected.returncode==0:
                rows=_json_rows(inspected);candidate=rows[0] if rows else {};labels=(candidate.get('Config') or {}).get('Labels') or {}
                if (IMAGE_RE.fullmatch(str(candidate.get('Id') or '')) and labels.get('org.cloudiff.snapshot')==snapshot_id
                        and labels.get('org.cloudiff.rootfs-sha256')==expected_sha256 and labels.get('org.cloudiff.service')==service):
                    row=candidate
                    if process.poll() is None:
                        process.terminate()
                        try:process.wait(timeout=10)
                        except subprocess.TimeoutExpired:process.kill();process.wait(timeout=10)
                    break
            code=process.poll()
            if code is not None:
                stdout,stderr=process.communicate()
                if code!=0:raise DeploymentError('compose_snapshot_image_import_failed','Root filesystem congelado não gerou imagem válida.',502,{'service':service,'error':(stderr or '')[-400:]})
                inspected=docker('image','inspect',tag,timeout=30,check=False);rows=_json_rows(inspected);row=rows[0] if rows else {};break
            if time.time()>=deadline:
                process.terminate()
                try:process.wait(timeout=10)
                except subprocess.TimeoutExpired:process.kill();process.wait(timeout=10)
                raise DeploymentError('compose_snapshot_image_import_timeout','Tempo excedido ao importar root filesystem congelado.',504,{'service':service})
            time.sleep(2)
    finally:
        if process.poll() is None:
            process.terminate()
            try:process.wait(timeout=10)
            except subprocess.TimeoutExpired:process.kill();process.wait(timeout=10)
    if not IMAGE_RE.fullmatch(str(row.get('Id') or '')):raise DeploymentError('compose_snapshot_image_import_failed','Root filesystem congelado não gerou imagem válida.',502,{'service':service})
    labels=(row.get('Config') or {}).get('Labels') or {}
    if labels.get('org.cloudiff.snapshot')!=snapshot_id or labels.get('org.cloudiff.rootfs-sha256')!=expected_sha256 or labels.get('org.cloudiff.service')!=service:raise DeploymentError('compose_snapshot_image_conflict','Imagem local do snapshot diverge do artefato congelado.',409,{'service':service})
    return str(row['Id']),tag


def _tar_contents(source:Path,target:Path)->None:
    target.parent.mkdir(parents=True,exist_ok=True)
    result=subprocess.run(['tar','--numeric-owner','-C',str(source),'-cpf',str(target),'.'],text=True,stdout=subprocess.PIPE,stderr=subprocess.PIPE,timeout=900)
    if result.returncode:raise DeploymentError('compose_snapshot_archive_failed','Não foi possível congelar um volume Compose.',502,{'source':str(source),'error':result.stderr[-400:]})
    os.chmod(target,0o600)


def _archive_retry_sleep(attempt:int)->None:
    if SNAPSHOT_ARCHIVE_RETRY_DELAY_SECONDS>0:
        time.sleep(SNAPSHOT_ARCHIVE_RETRY_DELAY_SECONDS*max(1,int(attempt)))


def _tar_container_path(container:str,source_path:str,target:Path)->None:
    if not container or not source_path.startswith('/') or '\x00' in container or '\x00' in source_path:raise DeploymentError('compose_snapshot_source_invalid','Origem do volume Compose inválida.',409)
    target.parent.mkdir(parents=True,exist_ok=True)
    source_path=source_path.rstrip('/') or '/'
    command=['docker','cp',f'{container}:{source_path}/.','-'];last_error=''
    for attempt in range(1,SNAPSHOT_ARCHIVE_ATTEMPTS+1):
        target.unlink(missing_ok=True)
        try:
            with target.open('wb') as output:
                result=subprocess.run(command,stdout=output,stderr=subprocess.PIPE,timeout=900)
        except subprocess.TimeoutExpired:
            target.unlink(missing_ok=True)
            raise DeploymentError('compose_snapshot_archive_timeout','Tempo excedido ao congelar volume Compose.',504,{'container':container,'destination':source_path,'attempts':attempt})
        if result.returncode==0 and target.is_file() and target.stat().st_size>0:
            os.chmod(target,0o600);return
        last_error=(result.stderr or b'').decode(errors='replace')[-400:] if result.returncode else 'empty_archive'
        target.unlink(missing_ok=True)
        if attempt<SNAPSHOT_ARCHIVE_ATTEMPTS:_archive_retry_sleep(attempt)
    raise DeploymentError('compose_snapshot_archive_failed','Não foi possível congelar um volume Compose pelo daemon Docker após retentativas seguras.',502,{'container':container,'destination':source_path,'attempts':SNAPSHOT_ARCHIVE_ATTEMPTS,'error':last_error})


def _tar_path(source:Path,target:Path)->None:
    target.parent.mkdir(parents=True,exist_ok=True);last_error=''
    command=['tar','--numeric-owner','-C',str(source.parent),'-cpf',str(target),source.name]
    for attempt in range(1,SNAPSHOT_ARCHIVE_ATTEMPTS+1):
        target.unlink(missing_ok=True)
        result=subprocess.run(command,text=True,stdout=subprocess.PIPE,stderr=subprocess.PIPE,timeout=900)
        if result.returncode==0 and target.is_file() and target.stat().st_size>0:
            os.chmod(target,0o600);return
        last_error=(result.stderr or '')[-400:] if result.returncode else 'empty_archive'
        target.unlink(missing_ok=True)
        if attempt<SNAPSHOT_ARCHIVE_ATTEMPTS:_archive_retry_sleep(attempt)
    raise DeploymentError('compose_snapshot_archive_failed','Não foi possível congelar um bind Compose após retentativas seguras.',502,{'source':str(source),'attempts':SNAPSHOT_ARCHIVE_ATTEMPTS,'error':last_error})


def _extract_tar(archive:Path,target:Path)->None:
    if not archive.is_file():raise DeploymentError('compose_snapshot_restore_failed','Arquivo do snapshot não existe.',502,{'archive':archive.name})
    image=inspect_image(PUBLICATION_BRIDGE_IMAGE_REF)
    if str(image.get('Id') or '')!=PUBLICATION_BRIDGE_IMAGE_ID:raise DeploymentError('snapshot_helper_image_mismatch','Imagem auxiliar de restauração diverge do digest homologado.',409)
    target.mkdir(parents=True,exist_ok=True)
    archive_path=archive.resolve();target_path=target.resolve()
    command=['run','--rm','--network','none','--user','0:0','--read-only','--cap-drop','ALL','--cap-add','CHOWN','--cap-add','DAC_OVERRIDE','--cap-add','FOWNER','--security-opt','no-new-privileges','--mount',f'type=bind,src={target_path},dst=/restore','--mount',f'type=bind,src={archive_path},dst=/snapshot.tar,readonly','--entrypoint','/bin/sh',PUBLICATION_BRIDGE_IMAGE_REF,'-c','cd /restore && tar --numeric-owner -xpf /snapshot.tar']
    result=docker(*command,timeout=900,check=False)
    if result.returncode:raise DeploymentError('compose_snapshot_restore_failed','Não foi possível restaurar um arquivo do snapshot pelo helper Docker.',502,{'archive':archive.name,'error':result.stderr[-400:]})


def _compose_overlay_roots(container:str,mount_destinations:list[str])->list[str]:
    result=docker('diff',container,timeout=120,check=False)
    if result.returncode:raise DeploymentError('compose_rootfs_diff_failed','Não foi possível validar o filesystem do serviço Compose.',502,{'container':container})
    mounts=sorted({str(x).rstrip('/') or '/' for x in mount_destinations},key=len,reverse=True)
    roots=set()
    unsupported=[]
    for raw in result.stdout.splitlines():
        parts=raw.split(' ',1)
        if len(parts)!=2:continue
        path=parts[1].strip()
        if not path.startswith('/'):continue
        if any(path==m or path.startswith(m+'/') or m.startswith(path.rstrip('/')+'/') for m in mounts):continue
        if any(path==p or path.startswith(p+'/') or p.startswith(path.rstrip('/')+'/') for p in COMPOSE_EPHEMERAL_PREFIXES):continue
        top='/'+path.strip('/').split('/',1)[0] if path.strip('/') else '/'
        if top=='/etc':roots.add('/etc')
        elif top not in {'/'}:unsupported.append(path)
    if unsupported:
        raise DeploymentError('compose_rootfs_drift_unsupported','O stack altera filesystem fora de volumes/binds em caminho ainda não publicável.',409,{'container':container,'paths':sorted(set(unsupported))[:24]})
    return sorted(roots)


def _compose_tcp_ports(row:dict)->list[int]:
    exposed=((row.get('Config') or {}).get('ExposedPorts') or {})
    result=[]
    for key in exposed:
        match=re.fullmatch(r'(\d+)/tcp',str(key))
        if match:
            port=int(match.group(1))
            if 1<=port<=65535:result.append(port)
    return sorted(set(result))


def _compose_public_port(row:dict)->int:
    labels=(row.get('Config') or {}).get('Labels') or {};raw=str(labels.get('org.cloudiff.public-port') or '')
    if raw.isdigit() and 1<=int(raw)<=65535:return int(raw)
    ports=_compose_tcp_ports(row)
    if 80 in ports:return 80
    if len(ports)==1:return ports[0]
    raise DeploymentError('compose_public_port_ambiguous','O serviço público Compose deve expor porta 80, uma única porta TCP ou org.cloudiff.public-port.',409,{'service':labels.get('com.docker.compose.service'),'ports':ports})


def _compose_source_rows(slug:str)->tuple[str,Path,str,list[dict]]:
    if not SLUG_RE.fullmatch(str(slug or '')):raise DeploymentError('invalid_project_slug','project_slug é inválido.',400)
    project='cloudif-'+slug
    ids=docker('ps','-a','--filter',f'label=com.docker.compose.project={project}','--format','{{.ID}}',timeout=30,check=False).stdout.splitlines()
    if not ids:raise DeploymentError('compose_source_not_found','Stack Compose vinculado não encontrado.',404,{'project':project})
    rows=_json_rows(docker('inspect',*ids,timeout=60));services=[];working_dirs=set()
    for row in rows:
        config=row.get('Config') or {};labels=config.get('Labels') or {}
        if str(labels.get('com.docker.compose.oneoff') or '').lower()=='true':continue
        service=str(labels.get('com.docker.compose.service') or '')
        if not SERVICE_RE.fullmatch(service):raise DeploymentError('compose_service_invalid','Serviço Compose sem identidade válida.',409,{'service':service})
        if not bool((row.get('State') or {}).get('Running')):raise DeploymentError('compose_source_not_running','Todos os serviços Compose devem estar ativos para gerar candidato.',409,{'service':service})
        host=row.get('HostConfig') or {};network_mode=str(host.get('NetworkMode') or '')
        if host.get('Privileged') or network_mode=='host' or network_mode.startswith('container:') or host.get('Devices') or host.get('DeviceRequests'):
            raise DeploymentError('compose_source_security_blocked','Stack Compose usa privilégio, device ou network mode não publicável.',409,{'service':service})
        caps={str(x).upper() for x in (host.get('CapAdd') or [])}
        dangerous=sorted(caps&COMPOSE_DANGEROUS_CAPS)
        if dangerous:raise DeploymentError('compose_source_capability_blocked','Stack Compose usa capability não publicável.',409,{'service':service,'capabilities':dangerous})
        work=str(labels.get('com.docker.compose.project.working_dir') or '')
        if not work or not Path(work).is_absolute():raise DeploymentError('compose_source_workdir_missing','Stack Compose não informa o checkout vinculado.',409,{'service':service})
        working_dirs.add(str(Path(work).resolve()));services.append(row)
    if not services or len(services)>MAX_SERVICES or len(working_dirs)!=1:raise DeploymentError('compose_source_invalid','Stack Compose possui composição ou checkout inconsistente.',409)
    working_dir=Path(next(iter(working_dirs)))
    git=subprocess.run(['git','-C',str(working_dir),'rev-parse','HEAD'],text=True,stdout=subprocess.PIPE,stderr=subprocess.PIPE,timeout=30)
    commit=git.stdout.strip() if git.returncode==0 else ''
    if not re.fullmatch(r'[a-f0-9]{40,64}',commit):raise DeploymentError('compose_source_git_unavailable','O checkout Forgejo do stack não possui HEAD válido.',409)
    return project,working_dir,commit,services


def compose_source_state(slug:str)->dict:
    project,working_dir,commit,rows=_compose_source_rows(slug);safe=[];publication_edges=[];fallback_edges=[]
    for row in rows:
        config=row.get('Config') or {};labels=config.get('Labels') or {};service=str(labels.get('com.docker.compose.service') or '')
        mounts=[];destinations=[]
        for item in row.get('Mounts') or []:
            kind=str(item.get('Type') or '');dest=str(item.get('Destination') or '');rw=bool(item.get('RW'))
            if kind not in {'volume','bind'} or not dest.startswith('/'):raise DeploymentError('compose_mount_unsupported','Mount Compose não publicável.',409,{'service':service,'type':kind,'destination':dest})
            source=Path(str(item.get('Source') or '')).resolve()
            if kind=='bind':
                try:source.relative_to(working_dir)
                except ValueError:raise DeploymentError('compose_bind_outside_checkout','Bind Compose precisa estar dentro do checkout Forgejo.',409,{'service':service,'destination':dest})
                source_ref=str(source.relative_to(working_dir))
            else:source_ref=str(item.get('Name') or '')
            mounts.append({'type':kind,'sourceRef':source_ref,'destination':dest,'rw':rw});destinations.append(dest)
        mounts=sorted(mounts,key=lambda item:(item['destination'],item['type'],item['sourceRef'],bool(item['rw'])))
        destinations=sorted(destinations)
        overlay_roots=[]
        networks=((row.get('NetworkSettings') or {}).get('Networks') or {})
        is_publication=PUBLICATION_NETWORK in networks
        requires_egress=False;network_contract=[]
        for network_name_source in sorted(networks):
            nrows=_json_rows(docker('network','inspect',network_name_source,timeout=30,check=False))
            internal=bool((nrows[0] if nrows else {}).get('Internal'))
            network_contract.append({'name':network_name_source,'internal':internal,'publication':network_name_source==PUBLICATION_NETWORK})
            if network_name_source!=PUBLICATION_NETWORK and not internal:requires_egress=True
        ports=_compose_tcp_ports(row);explicit=str(labels.get('org.cloudiff.public-port') or '')
        if is_publication:publication_edges.append((service,_compose_public_port(row)))
        elif explicit.isdigit() and 1<=int(explicit)<=65535:fallback_edges.append((service,int(explicit)))
        elif 80 in ports:fallback_edges.append((service,80))
        port=ports[0] if len(ports)==1 else 0
        env=[str(x) for x in (config.get('Env') or [])]
        host=row.get('HostConfig') or {}
        material={'service':service,'image_id':str(row.get('Image') or ''),'config_hash':str(labels.get('com.docker.compose.config-hash') or ''),'environment_digest':hashlib.sha256(canonical(sorted(env))).hexdigest(),'environment_names':sorted({x.split('=',1)[0] for x in env if '=' in x}),'entrypoint':config.get('Entrypoint') or [],'cmd':config.get('Cmd') or [],'user':str(config.get('User') or ''),'working_dir':str(config.get('WorkingDir') or ''),'mounts':mounts,'rootfs_overlays':overlay_roots,'rootfs_snapshot':'full-export','ports':ports,'port':port,'source_networks':network_contract,'requires_egress':requires_egress,'cap_add':sorted(str(x) for x in (host.get('CapAdd') or [])),'cap_drop':sorted(str(x) for x in (host.get('CapDrop') or [])),'read_only':bool(host.get('ReadonlyRootfs'))}
        material['service_digest']=hashlib.sha256(canonical(material)).hexdigest();safe.append(material)
    if publication_edges:
        if len(publication_edges)!=1:raise DeploymentError('compose_public_edge_invalid','Stack Compose deve possuir exatamente um serviço público.',409,{'edges':[x[0] for x in publication_edges]})
        edge_service,edge_port=publication_edges[0]
    else:
        if len(fallback_edges)!=1:raise DeploymentError('compose_public_edge_invalid','Stack Compose sem rede CloudIFF deve expor exatamente um serviço HTTP em 80/tcp ou declarar org.cloudiff.public-port.',409,{'edges':[x[0] for x in fallback_edges]})
        edge_service,edge_port=fallback_edges[0]
    for item in safe:
        if item.get('service')==edge_service:item['port']=edge_port
    safe=sorted(safe,key=lambda item:item['service'])
    digest=hashlib.sha256(canonical({'project':project,'source_commit':commit,'edge_service':edge_service,'edge_port':edge_port,'services':safe})).hexdigest()
    return {'ok':True,'source_kind':'linked-compose','project_slug':slug,'compose_project':project,'source_digest':digest,'source_commit':commit,'edge_service':edge_service,'edge_port':edge_port,'services':safe,'service_count':len(safe),'secretValuesIncluded':False,'effectsExecuted':False}




def _preview_runtime_row(slug:str,public_number:int,generation:int,expected_source_commit:str='',app_container:str='',source_checkout:str='')->tuple[str,Path,str,dict]:
    if not SLUG_RE.fullmatch(str(slug or '')) or not (1<=int(public_number)<=999999999 and 1<=int(generation)<=999999):
        raise DeploymentError('invalid_preview_runtime_request','Identidade do Preview é inválida.',400)
    numbered=f'cloudif-p{int(public_number)}-w{int(generation)}-preview-app';source_linked=f'cloudif-{slug}-preview-app';generic=f'cloudif-p{int(public_number)}-preview-web';name=str(app_container or numbered).strip()
    allowed={numbered,source_linked}
    if int(generation)==1:allowed.add(generic)
    if name not in allowed:raise DeploymentError('preview_runtime_identity_invalid','Nome do app do Preview não é uma identidade permitida.',409)
    rows=_json_rows(docker('inspect',name,timeout=30,check=False))
    if not rows:raise DeploymentError('preview_runtime_app_not_found','O app do Preview não foi localizado.',404,{'container':name})
    row=rows[0];state=row.get('State') or {};config=row.get('Config') or {};labels=config.get('Labels') or {};host=row.get('HostConfig') or {}
    if not state.get('Running') or state.get('Restarting') or state.get('Dead'):
        raise DeploymentError('preview_runtime_app_not_running','O app do Preview não está ativo.',409,{'container':name})
    project_label=str(labels.get('org.cloudiff.project') or labels.get('cloudif.project') or '')
    stage_label=str(labels.get('org.cloudiff.stage') or labels.get('com.cloudiff.environment') or labels.get('cloudif.stage') or '')
    if project_label!=slug or stage_label not in {'preview','restored-candidate'}:
        raise DeploymentError('preview_runtime_identity_invalid','O app do Preview não corresponde ao projeto/estágio solicitado.',409,{'container':name})
    declared_public=str(labels.get('org.cloudiff.public-number') or labels.get('cloudif.public-number') or '')
    declared_stage=str(labels.get('org.cloudiff.stage-number') or labels.get('cloudif.stage-number') or '')
    if declared_public and declared_public!=str(int(public_number)):
        raise DeploymentError('preview_runtime_identity_invalid','O número público do app diverge do Preview.',409)
    if declared_stage and declared_stage!=str(int(generation)):
        raise DeploymentError('preview_runtime_identity_invalid','A geração do app diverge do Preview.',409)
    if host.get('Privileged') or str(host.get('NetworkMode') or '')=='host' or str(host.get('NetworkMode') or '').startswith('container:') or host.get('Devices') or host.get('DeviceRequests'):
        raise DeploymentError('preview_runtime_security_blocked','O app do Preview usa privilégio/device/network mode não publicável.',409)
    caps={str(x).upper() for x in (host.get('CapAdd') or [])};dangerous=sorted(caps&COMPOSE_DANGEROUS_CAPS)
    if dangerous:raise DeploymentError('preview_runtime_capability_blocked','O app do Preview usa capability não publicável.',409,{'capabilities':dangerous})
    default_checkout=(Path('/etc/komodo/stacks')/('cloudif-'+slug)).resolve();source_link_checkout=(Path('/srv/cloudif')/slug/'preview'/'source').resolve();checkout=Path(source_checkout).resolve() if source_checkout else default_checkout
    if checkout not in {default_checkout,source_link_checkout}:raise DeploymentError('preview_runtime_checkout_invalid','Checkout do Preview não pertence a uma raiz autorizada.',409)
    if not (checkout/'.git').exists():raise DeploymentError('preview_runtime_git_unavailable','Checkout Forgejo do Preview não foi localizado.',409)
    git=subprocess.run(['git','-C',str(checkout),'rev-parse','HEAD'],text=True,stdout=subprocess.PIPE,stderr=subprocess.PIPE,timeout=30)
    commit=git.stdout.strip() if git.returncode==0 else ''
    if not re.fullmatch(r'[a-f0-9]{40,64}',commit):raise DeploymentError('preview_runtime_git_unavailable','Checkout Forgejo do Preview não possui HEAD válido.',409)
    if expected_source_commit and not hmac.compare_digest(commit,str(expected_source_commit)):
        raise DeploymentError('preview_runtime_source_commit_changed','O HEAD Forgejo mudou desde a validação do Preview.',409)
    runtime_commit=str(labels.get('org.cloudiff.source-commit') or labels.get('com.cloudiff.source-commit') or '').strip().lower()
    if runtime_commit and runtime_commit!=commit:
        raise DeploymentError('preview_runtime_source_commit_mismatch','O app do Preview não corresponde ao HEAD Forgejo validado.',409)
    return name,checkout,commit,row

def _preview_runtime_network_aliases(row:dict,name:str)->list[str]:
    aliases={str(name or '').strip()}
    short=str(row.get('Id') or '')[:12]
    for data in (((row.get('NetworkSettings') or {}).get('Networks') or {}).values()):
        for alias in (data or {}).get('Aliases') or []:
            alias=str(alias or '').strip()
            if alias and alias!=short:aliases.add(alias)
    return sorted(x for x in aliases if re.fullmatch(r'[A-Za-z0-9][A-Za-z0-9_.-]{0,126}',x or ''))


def _preview_runtime_services(slug:str,public_number:int,generation:int,app_name:str,app_row:dict)->list[tuple[str,str,dict,list[str]]]:
    rows=[('app',app_name,app_row,_preview_runtime_network_aliases(app_row,app_name))]
    source_linked=f'cloudif-{slug}-preview-app'
    if app_name!=source_linked:return rows
    prefix=f'cloudif-{slug}-preview-'
    names=sorted(set(docker('ps','-a','--format','{{.Names}}',timeout=30,check=False).stdout.splitlines()))
    for candidate in names:
        if candidate==app_name or not candidate.startswith(prefix):continue
        service=candidate[len(prefix):].strip()
        if not SERVICE_RE.fullmatch(service):continue
        inspected=_json_rows(docker('inspect',candidate,timeout=30,check=False))
        if not inspected:continue
        row=inspected[0];state=row.get('State') or {};config=row.get('Config') or {};labels=config.get('Labels') or {};host=row.get('HostConfig') or {}
        project_label=str(labels.get('org.cloudiff.project') or labels.get('com.cloudiff.project') or labels.get('cloudif.project') or '')
        stage_label=str(labels.get('org.cloudiff.stage') or labels.get('com.cloudiff.environment') or labels.get('cloudif.stage') or '')
        if project_label!=slug or stage_label not in {'preview','restored-candidate'}:continue
        if not state.get('Running') or state.get('Restarting') or state.get('Dead'):
            raise DeploymentError('preview_runtime_companion_not_running','Serviço companheiro do Preview não está ativo.',409,{'service':service,'container':candidate})
        network_mode=str(host.get('NetworkMode') or '')
        if host.get('Privileged') or network_mode=='host' or network_mode.startswith('container:') or host.get('Devices') or host.get('DeviceRequests'):
            raise DeploymentError('preview_runtime_security_blocked','Serviço companheiro usa privilégio/device/network mode não publicável.',409,{'service':service})
        caps={str(x).upper() for x in (host.get('CapAdd') or [])};dangerous=sorted(caps&COMPOSE_DANGEROUS_CAPS)
        if dangerous:raise DeploymentError('preview_runtime_capability_blocked','Serviço companheiro usa capability não publicável.',409,{'service':service,'capabilities':dangerous})
        rows.append((service,candidate,row,_preview_runtime_network_aliases(row,candidate)))
    services=[x[0] for x in rows]
    if len(services)!=len(set(services)):raise DeploymentError('preview_runtime_service_duplicate','Preview possui serviços com identidade duplicada.',409)
    if len(rows)>MAX_SERVICES:raise DeploymentError('preview_runtime_service_limit','Preview excede o número máximo de serviços publicáveis.',409,{'count':len(rows),'limit':MAX_SERVICES})
    return sorted(rows,key=lambda x:(0 if x[0]=='app' else 1,x[0],x[1]))


def _preview_runtime_bind_ref(source:Path,checkout:Path,public_number:int,generation:int,project_root:Path|None=None)->str:
    source=source.resolve();checkout=checkout.resolve();stage_root=Path(f'/srv/cloudif/stage-runtime/p{int(public_number)}/w{int(generation)}').resolve()
    preview_data_base=Path(os.environ.get('CLOUDIF_PREVIEW_DATA_ROOT','/srv/cloudif/preview-data')).resolve()
    preview_data_root=(preview_data_base/f'p{int(public_number)}'/f'w{int(generation)}').resolve()
    try:return 'checkout/'+str(source.relative_to(checkout))
    except ValueError:pass
    try:return 'stage-runtime/'+str(source.relative_to(stage_root))
    except ValueError:pass
    try:return 'preview-data/'+str(source.relative_to(preview_data_root))
    except ValueError:pass
    if project_root is not None:
        root=Path(project_root).resolve()
        try:return 'project-runtime/'+str(source.relative_to(root))
        except ValueError:pass
    raise DeploymentError('preview_runtime_bind_outside_allowed_roots','Bind do Preview está fora do checkout/stage-runtime/preview-data/projeto permitido.',409)


def _preview_runtime_edge_port(row:dict,public_number:int,generation:int)->int:
    try:return _compose_public_port(row)
    except DeploymentError:pass
    gateway=f'cloudif-p{int(public_number)}-w{int(generation)}-preview-web';inspect=docker('inspect',gateway,timeout=30,check=False)
    if inspect.returncode:raise DeploymentError('preview_runtime_public_port_ambiguous','O app não declara porta pública e a bridge Wn não foi localizada.',409)
    grow=(_json_rows(inspect) or [{}])[0];state=grow.get('State') or {}
    if not state.get('Running'):raise DeploymentError('preview_runtime_public_port_ambiguous','A bridge Wn não está ativa para resolver a porta do app.',409)
    rendered=docker('exec',gateway,'nginx','-T',timeout=30,check=False)
    if rendered.returncode:raise DeploymentError('preview_runtime_public_port_ambiguous','Não foi possível inspecionar a bridge Wn.',409)
    ports=sorted({int(x) for x in re.findall(r'proxy_pass\s+http://[^\s;:]+:(\d{1,5})',rendered.stdout or '') if 1<=int(x)<=65535})
    if len(ports)!=1:raise DeploymentError('preview_runtime_public_port_ambiguous','A bridge Wn não possui uma única porta upstream publicável.',409,{'ports':ports})
    return ports[0]


def preview_runtime_source_state(slug:str,public_number:int,generation:int,expected_source_commit:str='',app_container:str='',source_checkout:str='')->dict:
    name,checkout,commit,row=_preview_runtime_row(slug,public_number,generation,expected_source_commit,app_container,source_checkout)
    services=_preview_runtime_services(slug,public_number,generation,name,row);project_root=(Path('/srv/cloudif')/slug).resolve() if name==f'cloudif-{slug}-preview-app' else None;safe=[]
    edge_port=_preview_runtime_edge_port(row,public_number,generation)
    for service,container,item,aliases in services:
        config=item.get('Config') or {};host=item.get('HostConfig') or {};mounts=[]
        for mount in item.get('Mounts') or []:
            kind=str(mount.get('Type') or '');dest=str(mount.get('Destination') or '');rw=bool(mount.get('RW'))
            if kind not in {'volume','bind'} or not dest.startswith('/'):
                raise DeploymentError('preview_runtime_mount_unsupported','Mount do Preview não é publicável.',409,{'service':service,'type':kind,'destination':dest})
            if kind=='volume':source_ref=str(mount.get('Name') or '')
            else:source_ref=_preview_runtime_bind_ref(Path(str(mount.get('Source') or '')),checkout,public_number,generation,project_root)
            mounts.append({'type':kind,'sourceRef':source_ref,'destination':dest,'rw':rw})
        mounts=sorted(mounts,key=lambda x:(x['destination'],x['type'],x['sourceRef'],bool(x['rw'])))
        networks=((item.get('NetworkSettings') or {}).get('Networks') or {});network_contract=[];requires_egress=False
        for network_name_source in sorted(networks):
            nrows=_json_rows(docker('network','inspect',network_name_source,timeout=30,check=False));internal=bool((nrows[0] if nrows else {}).get('Internal'))
            network_contract.append({'name':network_name_source,'internal':internal,'publication':network_name_source==PUBLICATION_NETWORK})
            if network_name_source!=PUBLICATION_NETWORK and not internal:requires_egress=True
        ports=_compose_tcp_ports(item);port=edge_port if service=='app' else (ports[0] if len(ports)==1 else 0);env=[str(x) for x in (config.get('Env') or [])]
        material={'service':service,'source_container':container,'network_aliases':aliases,'image_id':str(item.get('Image') or ''),'environment_digest':hashlib.sha256(canonical(sorted(env))).hexdigest(),'environment_names':sorted({x.split('=',1)[0] for x in env if '=' in x}),'entrypoint':config.get('Entrypoint') or [],'cmd':config.get('Cmd') or [],'user':str(config.get('User') or ''),'working_dir':str(config.get('WorkingDir') or ''),'mounts':mounts,'rootfs_overlays':[],'rootfs_snapshot':'full-export','ports':ports,'port':port,'source_networks':network_contract,'requires_egress':requires_egress,'cap_add':sorted(str(x) for x in (host.get('CapAdd') or [])),'cap_drop':sorted(str(x) for x in (host.get('CapDrop') or [])),'read_only':bool(host.get('ReadonlyRootfs'))}
        material['service_digest']=hashlib.sha256(canonical(material)).hexdigest();safe.append(material)
    safe=sorted(safe,key=lambda x:x['service']);digest=hashlib.sha256(canonical({'source_kind':'preview-runtime','project_slug':slug,'public_number':int(public_number),'generation':int(generation),'source_commit':commit,'edge_service':'app','edge_port':edge_port,'services':safe})).hexdigest()
    return {'ok':True,'source_kind':'preview-runtime','project_slug':slug,'public_number':int(public_number),'generation':int(generation),'source_digest':digest,'source_commit':commit,'edge_service':'app','edge_port':edge_port,'services':safe,'service_count':len(safe),'secretValuesIncluded':False,'effectsExecuted':False}


def create_preview_runtime_snapshot(payload:Any)->dict:
    if not isinstance(payload,dict) or not set(payload).issubset({'project_slug','public_number','generation','expected_source_commit','app_container','source_checkout','snapshot_id'}) or not {'project_slug','public_number','generation'}.issubset(payload):
        raise DeploymentError('invalid_preview_runtime_snapshot_request','Pedido de snapshot do Preview inválido.',400)
    slug=str(payload.get('project_slug') or '').strip().lower();public_number=int(payload.get('public_number') or 0);generation=int(payload.get('generation') or 0);expected=str(payload.get('expected_source_commit') or '').strip().lower();app_container=str(payload.get('app_container') or '').strip();source_checkout=str(payload.get('source_checkout') or '').strip();requested_snapshot=str(payload.get('snapshot_id') or '').strip()
    if expected and not re.fullmatch(r'[a-f0-9]{40,64}',expected):raise DeploymentError('invalid_source_commit','Commit do Preview é inválido.',400)
    if requested_snapshot and not COMPOSE_SNAPSHOT_RE.fullmatch(requested_snapshot):raise DeploymentError('invalid_snapshot_id','snapshot_id inválido.',400)
    current=preview_runtime_source_state(slug,public_number,generation,expected,app_container,source_checkout);snapshot_id=requested_snapshot or ('snap_'+secrets.token_hex(12))
    connection=db();existing=connection.execute('select * from compose_snapshots where snapshot_id=?',(snapshot_id,)).fetchone();connection.close()
    if existing:
        if str(existing['project_slug'] or '')!=slug:raise DeploymentError('compose_snapshot_project_mismatch','snapshot_id pertence a outro projeto.',409)
        return _snapshot_safe_status(existing)
    now=int(time.time());stub={'source_kind':'preview-runtime','services':[],'captureStatus':'capturing'};connection=db()
    try:
        connection.execute('insert into compose_snapshots(snapshot_id,project_slug,source_digest,snapshot_digest,source_commit,edge_service,edge_port,manifest_json,status,created_at) values(?,?,?,?,?,?,?,?,?,?)',(snapshot_id,slug,current['source_digest'],'0'*64,str(current.get('source_commit') or expected),'app',int(current.get('edge_port') or 0),json.dumps(stub,ensure_ascii=False,separators=(',',':')),'capturing',now));connection.commit()
    finally:connection.close()
    app_name,checkout,commit,app_row=_preview_runtime_row(slug,public_number,generation,expected,app_container,source_checkout);services=_preview_runtime_services(slug,public_number,generation,app_name,app_row);project_root=(Path('/srv/cloudif')/slug).resolve() if app_name==f'cloudif-{slug}-preview-app' else None
    root=COMPOSE_SNAPSHOT_ROOT/snapshot_id;tmp=COMPOSE_SNAPSHOT_ROOT/('.'+snapshot_id+'.tmp-'+secrets.token_hex(4));COMPOSE_SNAPSHOT_ROOT.mkdir(parents=True,exist_ok=True);os.chmod(COMPOSE_SNAPSHOT_ROOT,0o700);tmp.mkdir(mode=0o700);paused=[];total=0;private={'project_slug':slug,'source_kind':'preview-runtime','public_number':public_number,'generation':generation,'source_commit':commit,'services':[]};safe_services=[]
    try:
        for service,name,row,aliases in services:
            docker('pause',name,timeout=30);paused.append(name)
        subprocess.run(['sync'],stdout=subprocess.DEVNULL,stderr=subprocess.DEVNULL,timeout=300)
        for service,name,row,aliases in services:
            config=row.get('Config') or {};host=row.get('HostConfig') or {};env=[str(x) for x in (config.get('Env') or [])];mount_records=[];safe_mounts=[]
            for index,item in enumerate(row.get('Mounts') or []):
                kind=str(item.get('Type') or '');dest=str(item.get('Destination') or '');rw=bool(item.get('RW'));source=Path(str(item.get('Source') or '')).resolve();archive=tmp/'artifacts'/service/f'mount-{index}.tar'
                if kind=='volume':source_ref=str(item.get('Name') or '');_tar_container_path(name,dest,archive)
                elif kind=='bind':source_ref=_preview_runtime_bind_ref(source,checkout,public_number,generation,project_root);_path_size(source);_tar_path(source,archive)
                else:raise DeploymentError('preview_runtime_mount_unsupported','Mount do Preview não é publicável.',409,{'service':service,'type':kind,'destination':dest})
                total+=archive.stat().st_size
                if total>COMPOSE_SNAPSHOT_MAX_BYTES:raise DeploymentError('compose_snapshot_too_large','Snapshot do Preview excede o limite configurado.',409,{'bytes':total,'limit':COMPOSE_SNAPSHOT_MAX_BYTES})
                mount_records.append({'type':kind,'source_ref':source_ref,'destination':dest,'rw':rw,'archive':str(archive.relative_to(tmp)),'source_name':source.name});safe_mounts.append({'type':kind,'sourceRef':source_ref,'destination':dest,'rw':rw,'file':archive.name,'bytes':archive.stat().st_size})
            rootfs_archive=tmp/'artifacts'/service/'rootfs.tar';_export_rootfs(name,rootfs_archive);total+=rootfs_archive.stat().st_size
            if total>COMPOSE_SNAPSHOT_MAX_BYTES:raise DeploymentError('compose_snapshot_too_large','Snapshot do Preview excede o limite configurado.',409,{'bytes':total,'limit':COMPOSE_SNAPSHOT_MAX_BYTES})
            rootfs={'archive':str(rootfs_archive.relative_to(tmp)),'sha256':'','bytes':rootfs_archive.stat().st_size}
            current_service=next((x for x in current.get('services') or [] if x.get('service')==service),{})
            spec={'service':service,'source_container':name,'network_aliases':aliases,'image_id':str(row.get('Image') or ''),'environment':env,'entrypoint':config.get('Entrypoint') or [],'cmd':config.get('Cmd') or [],'user':str(config.get('User') or ''),'working_dir':str(config.get('WorkingDir') or ''),'healthcheck':config.get('Healthcheck') or {},'cap_add':[str(x) for x in (host.get('CapAdd') or [])],'cap_drop':[str(x) for x in (host.get('CapDrop') or [])],'security_opt':[str(x) for x in (host.get('SecurityOpt') or [])],'read_only':bool(host.get('ReadonlyRootfs')),'pids_limit':host.get('PidsLimit'),'memory':int(host.get('Memory') or 0),'nano_cpus':int(host.get('NanoCpus') or 0),'shm_size':int(host.get('ShmSize') or 0),'tmpfs':host.get('Tmpfs') or {},'mounts':mount_records,'overlays':[],'rootfs':rootfs,'ports':_compose_tcp_ports(row),'requires_egress':bool(current_service.get('requires_egress'))}
            private['services'].append(spec);safe={'service':service,'source_container':name,'network_aliases':aliases,'image_id':str(row.get('Image') or ''),'environment_digest':hashlib.sha256(canonical(sorted(env))).hexdigest(),'environment_names':sorted({x.split('=',1)[0] for x in env if '=' in x}),'mounts':safe_mounts,'rootfs_overlays':[],'rootfs':{'sha256':'','bytes':rootfs['bytes']},'ports':_compose_tcp_ports(row),'port':int(current_service.get('port') or 0),'requires_egress':bool(current_service.get('requires_egress'))};safe_services.append(safe)
        for paused_name in reversed(paused):docker('unpause',paused_name,timeout=30)
        paused.clear()
        safe_by_service={item['service']:item for item in safe_services}
        for spec in private['services']:
            safe=safe_by_service[str(spec['service'])]
            for mount,safe_mount in zip(spec.get('mounts') or [],safe.get('mounts') or []):safe_mount['sha256']=_sha_file(tmp/str(mount['archive']))
            rootfs_path=tmp/str((spec.get('rootfs') or {}).get('archive') or '');rootfs_sha=_sha_file(rootfs_path);spec['rootfs']['sha256']=rootfs_sha;safe['rootfs']['sha256']=rootfs_sha;safe['service_digest']=hashlib.sha256(canonical(safe)).hexdigest()
        private_path=tmp/'private-spec.json';private_path.write_text(json.dumps(private,ensure_ascii=False,separators=(',',':')));os.chmod(private_path,0o600);safe_services=sorted(safe_services,key=lambda x:x['service'])
        manifest={'project_slug':slug,'source_kind':'preview-runtime','public_number':public_number,'generation':generation,'source_digest':current['source_digest'],'source_commit':commit,'edge_service':'app','edge_port':int(current['edge_port']),'services':safe_services,'private_spec_sha256':_sha_file(private_path),'artifact_bytes':sum(int(x.get('bytes') or 0) for svc in safe_services for x in (svc.get('mounts') or []))+sum(int((svc.get('rootfs') or {}).get('bytes') or 0) for svc in safe_services)}
        snapshot_digest=hashlib.sha256(canonical(manifest)).hexdigest();(tmp/'manifest.json').write_text(json.dumps(manifest,ensure_ascii=False,sort_keys=True,indent=2)+'\n');os.chmod(tmp/'manifest.json',0o600)
        if root.exists():shutil.rmtree(tmp,ignore_errors=True)
        else:os.replace(tmp,root);os.chmod(root,0o700)
        connection=db();connection.execute('update compose_snapshots set source_digest=?,snapshot_digest=?,source_commit=?,edge_service=?,edge_port=?,manifest_json=?,status=? where snapshot_id=?',(current['source_digest'],snapshot_digest,commit,'app',int(current['edge_port']),json.dumps(manifest,ensure_ascii=False,separators=(',',':')),'ready',snapshot_id));connection.commit();saved=connection.execute('select * from compose_snapshots where snapshot_id=?',(snapshot_id,)).fetchone();connection.close();return _snapshot_safe_status(saved)
    except Exception as error:
        shutil.rmtree(tmp,ignore_errors=True);code=str(error.code if isinstance(error,DeploymentError) else type(error).__name__);failed={'source_kind':'preview-runtime','services':[],'captureStatus':'failed','captureErrorCode':code}
        connection=db()
        try:connection.execute('update compose_snapshots set manifest_json=?,status=? where snapshot_id=?',(json.dumps(failed,ensure_ascii=False,separators=(',',':')),'failed',snapshot_id));connection.commit()
        finally:connection.close()
        raise
    finally:
        for name in reversed(paused):docker('unpause',name,timeout=30,check=False)


def _snapshot_safe_status(row:sqlite3.Row)->dict:
    manifest=json.loads(row['manifest_json'] or '{}');status=str(row['status'] or '')
    return {'ok':status in {'capturing','ready'},'source_kind':str(manifest.get('source_kind') or 'linked-compose'),'snapshot_id':row['snapshot_id'],'project_slug':row['project_slug'],'source_digest':row['source_digest'],'snapshot_digest':row['snapshot_digest'],'source_commit':row['source_commit'],'edge_service':row['edge_service'],'edge_port':int(row['edge_port']),'services':manifest.get('services') or [],'status':status,'errorCode':str(manifest.get('captureErrorCode') or ''),'created_at':int(row['created_at']),'cloneIncludesPrivateEnvironment':status=='ready','cloneIncludesWritableVolumeData':status=='ready','homologationCloneMode':'full-runtime-clone','productionPromotionMode':'same-homologated-deployment','secretValuesIncluded':False,'secretValuesPersistedRootOnly':status=='ready','effectsExecuted':False}


def compose_snapshot_status(snapshot_id:str)->dict:
    if not COMPOSE_SNAPSHOT_RE.fullmatch(str(snapshot_id or '')):raise DeploymentError('invalid_snapshot_id','snapshot_id inválido.',400)
    connection=db();row=connection.execute('select * from compose_snapshots where snapshot_id=?',(snapshot_id,)).fetchone();connection.close()
    if not row:raise DeploymentError('compose_snapshot_not_found','Snapshot Compose não encontrado.',404)
    return _snapshot_safe_status(row)


def remove_compose_snapshot(snapshot_id:str)->dict:
    if not COMPOSE_SNAPSHOT_RE.fullmatch(str(snapshot_id or '')):raise DeploymentError('invalid_snapshot_id','snapshot_id inválido.',400)
    connection=db();row=connection.execute('select * from compose_snapshots where snapshot_id=?',(snapshot_id,)).fetchone()
    if not row:
        connection.close();return {'ok':True,'snapshot_id':snapshot_id,'status':'removed','removed':True,'idempotent':True,'secretValuesIncluded':False}
    active=connection.execute("select deployment_id,status from deployments where snapshot_id=? and status='running' order by deployment_id",(snapshot_id,)).fetchall()
    connection.close()
    if active:raise DeploymentError('compose_snapshot_in_use','Snapshot ainda pertence a deployment ativo.',409,{'deployments':[str(x['deployment_id']) for x in active]})
    ids=docker('ps','-aq','--filter',f'label=org.cloudiff.snapshot={snapshot_id}',timeout=30,check=False).stdout.splitlines()
    if ids:raise DeploymentError('compose_snapshot_containers_exist','Snapshot ainda possui containers associados.',409,{'containerCount':len(ids)})
    root=COMPOSE_SNAPSHOT_ROOT/snapshot_id;removed_bytes=0
    if root.exists():
        try:removed_bytes=_path_size(root)
        except Exception:removed_bytes=0
        shutil.rmtree(root,ignore_errors=False)
    for tmp in COMPOSE_SNAPSHOT_ROOT.glob('.'+snapshot_id+'.tmp-*'):shutil.rmtree(tmp,ignore_errors=True)
    image_ids=[]
    listed=docker('images','--filter',f'label=org.cloudiff.snapshot={snapshot_id}','--format','{{.ID}}',timeout=60,check=False)
    for image_id in sorted(set(x.strip() for x in listed.stdout.splitlines() if x.strip())):
        result=docker('image','rm',image_id,timeout=300,check=False)
        if result.returncode==0:image_ids.append(image_id)
    safe=_snapshot_safe_status(row)
    connection=db();connection.execute('begin immediate');connection.execute('delete from compose_snapshots where snapshot_id=?',(snapshot_id,));connection.commit();connection.close()
    safe.update({'ok':True,'status':'removed','removed':True,'idempotent':False,'artifactBytesRemoved':removed_bytes,'imagesRemoved':len(image_ids),'secretValuesIncluded':False});return safe


def _snapshot_archive_record(path:Path)->dict:
    return {'file':path.name,'sha256':_sha_file(path),'bytes':path.stat().st_size}


def create_compose_snapshot(slug:str,expected_source_digest:str,deployment_id:str,expected_source_commit:str='')->dict:
    if not SHA_RE.fullmatch(str(expected_source_digest or '')):raise DeploymentError('invalid_source_digest','source_digest inválido.',400)
    if not DEPLOYMENT_RE.fullmatch(str(deployment_id or '')):raise DeploymentError('invalid_deployment_id','deployment_id inválido.',400)
    current=compose_source_state(slug)
    if not hmac.compare_digest(current['source_digest'],expected_source_digest):raise DeploymentError('compose_source_changed','O stack mudou depois do plano; gere o candidato novamente.',409)
    if expected_source_commit and not hmac.compare_digest(current['source_commit'],str(expected_source_commit)):raise DeploymentError('compose_source_commit_changed','O HEAD Forgejo mudou depois do plano.',409)
    snapshot_id='snap_'+hashlib.sha256((slug+'|'+deployment_id+'|'+expected_source_digest).encode()).hexdigest()[:24]
    connection=db();row=connection.execute('select * from compose_snapshots where snapshot_id=?',(snapshot_id,)).fetchone();connection.close()
    if row:return _snapshot_safe_status(row)
    project,working_dir,commit,rows=_compose_source_rows(slug);root=COMPOSE_SNAPSHOT_ROOT/snapshot_id;tmp=COMPOSE_SNAPSHOT_ROOT/('.'+snapshot_id+'.tmp-'+secrets.token_hex(4))
    COMPOSE_SNAPSHOT_ROOT.mkdir(parents=True,exist_ok=True);os.chmod(COMPOSE_SNAPSHOT_ROOT,0o700);tmp.mkdir(mode=0o700)
    paused=[];private={'project_slug':slug,'compose_project':project,'source_commit':commit,'services':[]};safe_services=[];total=0
    try:
        for row in rows:
            name=str(row.get('Name') or '').lstrip('/');docker('pause',name,timeout=30);paused.append(name)
        subprocess.run(['sync'],stdout=subprocess.DEVNULL,stderr=subprocess.DEVNULL,timeout=300)
        for row in sorted(rows,key=lambda r:str(((r.get('Config') or {}).get('Labels') or {}).get('com.docker.compose.service') or '')):
            config=row.get('Config') or {};host=row.get('HostConfig') or {};labels=config.get('Labels') or {};service=str(labels.get('com.docker.compose.service') or '');name=str(row.get('Name') or '').lstrip('/')
            env=[str(x) for x in (config.get('Env') or [])];mount_records=[];safe_mounts=[];destinations=[]
            for index,item in enumerate(row.get('Mounts') or []):
                kind=str(item.get('Type') or '');dest=str(item.get('Destination') or '');rw=bool(item.get('RW'));source=Path(str(item.get('Source') or '')).resolve();archive=tmp/'artifacts'/service/f'mount-{index}.tar'
                if kind=='volume':
                    source_ref=str(item.get('Name') or '')
                    _tar_container_path(name,dest,archive)
                elif kind=='bind':
                    try:source_ref=str(source.relative_to(working_dir))
                    except ValueError:raise DeploymentError('compose_bind_outside_checkout','Bind Compose precisa estar dentro do checkout Forgejo.',409,{'service':service,'destination':dest})
                    _path_size(source)
                    _tar_path(source,archive)
                else:raise DeploymentError('compose_mount_unsupported','Mount Compose não publicável.',409,{'service':service,'type':kind})
                total+=archive.stat().st_size
                if total>COMPOSE_SNAPSHOT_MAX_BYTES:raise DeploymentError('compose_snapshot_too_large','Snapshot Compose excede o limite configurado.',409,{'bytes':total,'limit':COMPOSE_SNAPSHOT_MAX_BYTES})
                rec={'type':kind,'source_ref':source_ref,'destination':dest,'rw':rw,'archive':str(archive.relative_to(tmp)),'source_name':source.name};mount_records.append(rec);safe_mounts.append({'type':kind,'sourceRef':source_ref,'destination':dest,'rw':rw,**_snapshot_archive_record(archive)});destinations.append(dest)
            rootfs_archive=tmp/'artifacts'/service/'rootfs.tar';_export_rootfs(name,rootfs_archive);total+=rootfs_archive.stat().st_size
            if total>COMPOSE_SNAPSHOT_MAX_BYTES:raise DeploymentError('compose_snapshot_too_large','Snapshot Compose excede o limite configurado.',409,{'bytes':total,'limit':COMPOSE_SNAPSHOT_MAX_BYTES})
            rootfs_record={'archive':str(rootfs_archive.relative_to(tmp)),'sha256':_sha_file(rootfs_archive),'bytes':rootfs_archive.stat().st_size}
            overlays=[];safe_overlays=[]
            entry=config.get('Entrypoint') or [];cmd=config.get('Cmd') or [];health=config.get('Healthcheck') or {}
            private['services'].append({'service':service,'image_id':str(row.get('Image') or ''),'environment':env,'entrypoint':entry,'cmd':cmd,'user':str(config.get('User') or ''),'working_dir':str(config.get('WorkingDir') or ''),'healthcheck':health,'cap_add':[str(x) for x in (host.get('CapAdd') or [])],'cap_drop':[str(x) for x in (host.get('CapDrop') or [])],'security_opt':[str(x) for x in (host.get('SecurityOpt') or [])],'read_only':bool(host.get('ReadonlyRootfs')),'pids_limit':host.get('PidsLimit'),'memory':int(host.get('Memory') or 0),'nano_cpus':int(host.get('NanoCpus') or 0),'shm_size':int(host.get('ShmSize') or 0),'tmpfs':host.get('Tmpfs') or {},'mounts':mount_records,'overlays':overlays,'rootfs':rootfs_record,'ports':_compose_tcp_ports(row),'requires_egress':bool(next((item.get('requires_egress') for item in current.get('services') or [] if item.get('service')==service),False))})
            safe={'service':service,'image_id':str(row.get('Image') or ''),'environment_digest':hashlib.sha256(canonical(sorted(env))).hexdigest(),'environment_names':sorted({x.split('=',1)[0] for x in env if '=' in x}),'mounts':safe_mounts,'rootfs_overlays':safe_overlays,'rootfs':{'sha256':rootfs_record['sha256'],'bytes':rootfs_record['bytes']},'ports':_compose_tcp_ports(row),'port':_compose_public_port(row) if service==current['edge_service'] else (_compose_tcp_ports(row)[0] if _compose_tcp_ports(row) else 0),'requires_egress':bool(next((item.get('requires_egress') for item in current.get('services') or [] if item.get('service')==service),False))}
            safe['service_digest']=hashlib.sha256(canonical(safe)).hexdigest();safe_services.append(safe)
    except Exception:
        shutil.rmtree(tmp,ignore_errors=True)
        raise
    finally:
        for name in reversed(paused):docker('unpause',name,timeout=30,check=False)
    safe_by_service={item['service']:item for item in safe_services}
    for spec in private['services']:
        service=str(spec['service']);raw=tmp/str((spec.get('rootfs') or {}).get('archive') or '')
        compressed=_compress_rootfs(raw);record={'archive':str(compressed.relative_to(tmp)),'sha256':_sha_file(compressed),'bytes':compressed.stat().st_size}
        spec['rootfs']=record;safe_by_service[service]['rootfs']={'sha256':record['sha256'],'bytes':record['bytes']}
    private_path=tmp/'private-spec.json';private_path.write_text(json.dumps(private,ensure_ascii=False,separators=(',',':')));os.chmod(private_path,0o600)
    manifest={'project_slug':slug,'source_kind':'linked-compose','source_digest':current['source_digest'],'source_commit':commit,'edge_service':current['edge_service'],'edge_port':int(current['edge_port']),'services':sorted(safe_services,key=lambda x:x['service']),'private_spec_sha256':_sha_file(private_path),'artifact_bytes':sum(item.get('bytes',0) for svc in safe_services for item in (svc.get('mounts') or [])+(svc.get('rootfs_overlays') or []))+sum(int((svc.get('rootfs') or {}).get('bytes') or 0) for svc in safe_services)}
    snapshot_digest=hashlib.sha256(canonical(manifest)).hexdigest();(tmp/'manifest.json').write_text(json.dumps(manifest,ensure_ascii=False,sort_keys=True,indent=2)+'\n');os.chmod(tmp/'manifest.json',0o600)
    if root.exists():shutil.rmtree(tmp,ignore_errors=True)
    else:os.replace(tmp,root);os.chmod(root,0o700)
    now=int(time.time());connection=db();connection.execute('insert into compose_snapshots(snapshot_id,project_slug,source_digest,snapshot_digest,source_commit,edge_service,edge_port,manifest_json,status,created_at) values(?,?,?,?,?,?,?,?,?,?)',(snapshot_id,slug,current['source_digest'],snapshot_digest,commit,current['edge_service'],int(current['edge_port']),json.dumps(manifest,ensure_ascii=False,separators=(',',':')),'ready',now));connection.commit();row=connection.execute('select * from compose_snapshots where snapshot_id=?',(snapshot_id,)).fetchone();connection.close();return _snapshot_safe_status(row)


def _restore_volume_archive(archive:Path,volume:str)->None:
    image=inspect_image(PUBLICATION_BRIDGE_IMAGE_REF)
    if str(image.get('Id') or '')!=PUBLICATION_BRIDGE_IMAGE_ID:raise DeploymentError('snapshot_helper_image_mismatch','Imagem auxiliar de restauração diverge do digest homologado.',409)
    command=['run','--rm','--network','none','--user','0:0','--mount',f'type=volume,src={volume},dst=/restore','--mount',f'type=bind,src={archive},dst=/snapshot.tar,readonly','--entrypoint','/bin/sh',PUBLICATION_BRIDGE_IMAGE_REF,'-c','cd /restore && tar -xpf /snapshot.tar']
    docker(*command,timeout=900)


def _health_options(health:dict)->list[str]:
    test=health.get('Test') or []
    if not test:return []
    if not isinstance(test,list) or len(test)<2 or test[0] not in {'CMD-SHELL','CMD'}:raise DeploymentError('compose_healthcheck_unsupported','Healthcheck Compose deve usar CMD-SHELL ou CMD.',409)
    if test[0]=='CMD-SHELL':health_cmd=str(test[1])
    else:health_cmd='exec '+shlex.join(str(item) for item in test[1:])
    out=['--health-cmd',health_cmd]
    for key,opt in (('Interval','--health-interval'),('Timeout','--health-timeout'),('StartPeriod','--health-start-period')):
        value=int(health.get(key) or 0)
        if value>0:out.extend([opt,str(value)+'ns'])
    retries=int(health.get('Retries') or 0)
    if retries>0:out.extend(['--health-retries',str(retries)])
    return out


def _compose_container_ready(name:str)->tuple[bool,str]:
    rows=_json_rows(docker('inspect',name,timeout=30,check=False))
    if not rows:return False,'missing'
    state=rows[0].get('State') or {}
    if not state.get('Running'):return False,str(state.get('Status') or 'stopped')
    health=state.get('Health') or {}
    status=str(health.get('Status') or '')
    return (status=='healthy',status) if status else (True,'running')


def _compose_effective_variables(variables:dict,service:str)->dict[str,str]:
    if not isinstance(variables,dict):raise DeploymentError('invalid_variables','Variáveis inválidas.',400)
    global_values=variables.get('') or {};service_values=variables.get(service) or {}
    if not isinstance(global_values,dict) or not isinstance(service_values,dict):raise DeploymentError('invalid_variables','Variáveis globais ou por serviço inválidas.',400,{'service':service})
    merged={str(k):str(v) for k,v in global_values.items()}
    merged.update({str(k):str(v) for k,v in service_values.items()})
    for name in merged:
        if not ENV_NAME_RE.fullmatch(name):raise DeploymentError('invalid_environment_name','Nome de variável de ambiente inválido.',400,{'service':service,'name':name})
    return merged


def _normalize_reconfigure_map(raw:Any,services:set[str],kind:str)->dict:
    if raw is None:return {}
    if not isinstance(raw,dict):raise DeploymentError('invalid_variables',kind+' inválido.',400)
    out={}
    for service,value in raw.items():
        service=str(service)
        if service!='' and service not in services:raise DeploymentError('invalid_service_name','Serviço de variável não pertence ao deployment.',400,{'service':service})
        if kind=='values':
            if not isinstance(value,dict):raise DeploymentError('invalid_variables','Valores por serviço inválidos.',400,{'service':service})
            normalized={}
            for name,item in value.items():
                name=str(name)
                if not ENV_NAME_RE.fullmatch(name):raise DeploymentError('invalid_environment_name','Nome de variável de ambiente inválido.',400,{'service':service,'name':name})
                if isinstance(item,(dict,list,tuple,set)) or item is None:raise DeploymentError('invalid_variable_value','Valor de variável inválido.',400,{'service':service,'name':name})
                normalized[name]=str(item)
            out[service]=normalized
        else:
            if not isinstance(value,list):raise DeploymentError('invalid_variables','Nomes gerenciados por serviço inválidos.',400,{'service':service})
            names=sorted(set(str(name) for name in value))
            if any(not ENV_NAME_RE.fullmatch(name) for name in names):raise DeploymentError('invalid_environment_name','Nome de variável de ambiente inválido.',400,{'service':service})
            out[service]=names
    return out


def _compose_reconfigure_create_from_inspect(deployment_id:str,service:str,old:dict,new_env:dict)->str:
    config=old.get('Config') or {};host=old.get('HostConfig') or {};networks=((old.get('NetworkSettings') or {}).get('Networks') or {})
    name=container_name(deployment_id,service);path=env_file(deployment_id,service,new_env);command=['create','--name',name]
    primary=network_name(deployment_id)
    if primary in networks:
        command.extend(['--network',primary,'--network-alias',service])
        aliases=[str(x) for x in (networks.get(primary,{}).get('Aliases') or [])]
        for alias in sorted(set(x for x in aliases if x not in {service,name,deployment_id} and not re.fullmatch(r'[a-f0-9]{64}',x) and re.fullmatch(r'[A-Za-z0-9][A-Za-z0-9_.-]{0,126}',x))):
            command.extend(['--network-alias',alias])
    restart=(host.get('RestartPolicy') or {}).get('Name') or 'unless-stopped';command.extend(['--restart',str(restart),'--env-file',str(path)])
    for key,value in sorted((config.get('Labels') or {}).items()):
        if value is not None:command.extend(['--label',str(key)+'='+str(value)])
    if host.get('ReadonlyRootfs'):command.append('--read-only')
    user=str(config.get('User') or '')
    if user:command.extend(['--user',user])
    workdir=str(config.get('WorkingDir') or '')
    if workdir:command.extend(['--workdir',workdir])
    for cap in host.get('CapAdd') or []:command.extend(['--cap-add',str(cap)])
    for cap in host.get('CapDrop') or []:command.extend(['--cap-drop',str(cap)])
    for opt in host.get('SecurityOpt') or []:
        if str(opt):command.extend(['--security-opt',str(opt)])
    pids=host.get('PidsLimit')
    if pids not in (None,0,-1):command.extend(['--pids-limit',str(int(pids))])
    memory=int(host.get('Memory') or 0)
    if memory>0:command.extend(['--memory',str(memory)])
    nano=int(host.get('NanoCpus') or 0)
    if nano>0:command.extend(['--cpus',str(nano/1_000_000_000)])
    shm=int(host.get('ShmSize') or 0)
    if shm>0:command.extend(['--shm-size',str(shm)])
    for tmp_path,tmp_value in (host.get('Tmpfs') or {}).items():
        command.extend(['--tmpfs',str(tmp_path)+((':'+str(tmp_value)) if tmp_value else '')])
    health=config.get('Healthcheck') or {}
    if health:command.extend(_health_options(health))
    for mount in old.get('Mounts') or []:
        kind=str(mount.get('Type') or '');dest=str(mount.get('Destination') or '');rw=bool(mount.get('RW'))
        if kind=='volume':
            src=str(mount.get('Name') or '')
            if src and dest:command.extend(['--mount',f'type=volume,src={src},dst={dest}'+('' if rw else ',readonly')])
        elif kind=='bind':
            src=str(mount.get('Source') or '')
            if src and dest:command.extend(['--mount',f'type=bind,src={src},dst={dest}'+('' if rw else ',readonly')])
    entry=[str(x) for x in (config.get('Entrypoint') or [])];cmd=[str(x) for x in (config.get('Cmd') or [])]
    if entry:command.extend(['--entrypoint',entry[0]])
    image=str(old.get('Image') or '')
    if not IMAGE_RE.fullmatch(image):raise DeploymentError('compose_reconfigure_image_invalid','Imagem do container atual não é imutável.',409,{'service':service})
    command.append(image)
    if entry:command.extend(entry[1:])
    command.extend(cmd)
    try:cid=docker(*command,timeout=900).stdout.strip()
    finally:path.unlink(missing_ok=True)
    for network,info in networks.items():
        if network==primary:continue
        aliases=[str(x) for x in (info.get('Aliases') or [])]
        args=['network','connect']
        for alias in sorted(set(x for x in aliases if x not in {name,deployment_id} and not re.fullmatch(r'[a-f0-9]{64}',x) and re.fullmatch(r'[A-Za-z0-9][A-Za-z0-9_.-]{0,126}',x))):
            args.extend(['--alias',alias])
        args.extend([network,name]);docker(*args,timeout=30)
    return cid


def _recover_compose_reconfigure_pair(deployment_id:str,service:str)->None:
    final=container_name(deployment_id,service);backup=final+'-envbak'
    backup_exists=docker('inspect',backup,timeout=20,check=False).returncode==0
    if not backup_exists:return
    final_exists=docker('inspect',final,timeout=20,check=False).returncode==0
    if final_exists:
        ready,_=_compose_container_ready(final)
        if ready:
            docker('rm','-f',backup,timeout=60,check=False);return
        docker('rm','-f',final,timeout=60,check=False)
    docker('rename',backup,final,timeout=30)
    docker('start',final,timeout=60)


def recover_interrupted_compose_reconfigurations()->dict:
    recovered=[];cleaned=[]
    listed=docker('ps','-a','--format','{{.Names}}',timeout=30,check=False)
    for backup in sorted(x.strip() for x in listed.stdout.splitlines() if x.strip().endswith('-envbak')):
        rows=_json_rows(docker('inspect',backup,timeout=20,check=False))
        if not rows:continue
        labels=(rows[0].get('Config') or {}).get('Labels') or {};deployment_id=str(labels.get('org.cloudiff.deployment') or '');service=str(labels.get('org.cloudiff.service') or '')
        if not DEPLOYMENT_RE.fullmatch(deployment_id) or not SERVICE_RE.fullmatch(service):continue
        final=container_name(deployment_id,service)
        if docker('inspect',final,timeout=20,check=False).returncode==0:
            ready,_=_compose_container_ready(final)
            if ready:docker('rm','-f',backup,timeout=60,check=False);cleaned.append(backup);continue
            docker('rm','-f',final,timeout=60,check=False)
        docker('rename',backup,final,timeout=30);docker('start',final,timeout=60);recovered.append(final)
    return {'recovered':recovered,'cleaned':cleaned}


def reconfigure_compose_deployment(payload:Any)->dict:
    if not isinstance(payload,dict):raise DeploymentError('invalid_request','Pedido de reconfiguração inválido.',400)
    required={'deployment_id','project_slug','environment','values_by_service','managed_names_by_service','variables_digest','runtime_environment_digest','environment_digest'}
    if not required.issubset(payload):raise DeploymentError('required_field_missing','Campos obrigatórios estão ausentes.',400,{'missing':sorted(required-set(payload))})
    deployment_id=str(payload.get('deployment_id') or '');slug=str(payload.get('project_slug') or '');environment=str(payload.get('environment') or '')
    if not DEPLOYMENT_RE.fullmatch(deployment_id) or not SLUG_RE.fullmatch(slug) or environment not in ENVIRONMENTS:raise DeploymentError('invalid_request','Identidade de reconfiguração inválida.',400)
    connection=db();row=connection.execute('select * from deployments where deployment_id=?',(deployment_id,)).fetchone();state=connection.execute('select * from runtime_states where deployment_id=?',(deployment_id,)).fetchone();connection.close()
    if not row or str(row['status'])!='running':raise DeploymentError('deployment_not_found','Deployment ativo não encontrado.',404)
    if str(row['project_slug'])!=slug or str(row['environment'])!=environment:raise DeploymentError('deployment_identity_mismatch','Deployment pertence a outro projeto ou ambiente.',409)
    snapshot_id=str(row['snapshot_id'] or '')
    if not COMPOSE_SNAPSHOT_RE.fullmatch(snapshot_id):raise DeploymentError('compose_snapshot_required','Reconfiguração exige deployment baseado em snapshot.',409)
    services=json.loads(row['services_json'] or '[]');service_names={str(x.get('service') or '') for x in services if isinstance(x,dict)}
    if not service_names or '' in service_names:raise DeploymentError('compose_services_invalid','Deployment não possui serviços reconfiguráveis.',409)
    values=_normalize_reconfigure_map(payload.get('values_by_service'),service_names,'values');managed=_normalize_reconfigure_map(payload.get('managed_names_by_service'),service_names,'names')
    material={'managed_names_by_service':managed,'values_by_service':values};digest=str(payload.get('variables_digest') or '')
    if not SHA_RE.fullmatch(digest) or not hmac.compare_digest(hashlib.sha256(canonical(material)).hexdigest(),digest):raise DeploymentError('variables_digest_mismatch','As variáveis mudaram durante a reconfiguração.',409)
    runtime_digest=str(payload.get('runtime_environment_digest') or '');environment_digest=str(payload.get('environment_digest') or '')
    if not SHA_RE.fullmatch(runtime_digest) or not SHA_RE.fullmatch(environment_digest):raise DeploymentError('invalid_digest','Digest do ambiente é inválido.',400)
    if str(row['variables_digest'] or '')==digest and state and str(state['runtime_environment_digest'] or '')==runtime_digest and str(state['environment_digest'] or '')==environment_digest:
        return {'ok':True,'deploymentId':deployment_id,'deployment_id':deployment_id,'environment':environment,'changedServices':[],'deploymentIdentityPreserved':True,'snapshotPreserved':True,'volumesPreserved':True,'containersRecreated':False,'idempotent':True,'secretValuesIncluded':False}
    for service in sorted(service_names):_recover_compose_reconfigure_pair(deployment_id,service)
    previous_names={}
    if state:
        try:previous_names=json.loads(state['variable_names_json'] or '{}')
        except Exception:previous_names={}
    global_previous=set(str(x) for x in (previous_names.get('') or []));global_new=set(str(x) for x in (managed.get('') or []))
    old_inspects={};new_envs={}
    for service in sorted(service_names):
        name=container_name(deployment_id,service);rows=_json_rows(docker('inspect',name,timeout=30,check=False))
        if not rows:raise DeploymentError('deployment_container_missing','Container do deployment não foi encontrado.',409,{'service':service})
        old=rows[0];old_inspects[service]=old;current={}
        for item in ((old.get('Config') or {}).get('Env') or []):
            if '=' in str(item):key,value=str(item).split('=',1);current[key]=value
        remove=global_previous|set(str(x) for x in (previous_names.get(service) or []))|global_new|set(str(x) for x in (managed.get(service) or []))
        for key in remove:current.pop(key,None)
        current.update(_compose_effective_variables(values,service));new_envs[service]=current
    old_names={service:container_name(deployment_id,service) for service in service_names};backup_names={service:old_names[service]+'-envbak' for service in service_names};created=[]
    try:
        for service in sorted(service_names):
            docker('stop','-t','30',old_names[service],timeout=60);docker('rename',old_names[service],backup_names[service],timeout=30)
        new_ids={}
        for service in sorted(service_names):
            cid=_compose_reconfigure_create_from_inspect(deployment_id,service,old_inspects[service],new_envs[service]);created.append(old_names[service]);new_ids[service]=cid
        for name in created:docker('start',name,timeout=60)
        deadline=time.time()+900;pending=set(created);last={}
        while pending and time.time()<deadline:
            for name in list(pending):
                ready,status=_compose_container_ready(name);last[name]=status
                if ready:pending.remove(name)
            if pending:time.sleep(2)
        if pending:raise DeploymentError('compose_reconfigure_health_failed','Um ou mais serviços reconfigurados não ficaram saudáveis.',409,{'pending':sorted(pending),'status':last})
        now=int(time.time());updated_services=[]
        for item in services:
            item=dict(item);service=str(item.get('service') or '');item['container_id']=new_ids[service];item['variable_names']=sorted(new_envs[service]);updated_services.append(item)
        effective_names={service:sorted(_compose_effective_variables(values,service)) for service in sorted(service_names)}
        connection=db();connection.execute('begin immediate')
        connection.execute('update deployments set variables_digest=?,services_json=?,updated_at=? where deployment_id=?',(digest,json.dumps(updated_services,separators=(',',':')),now,deployment_id))
        connection.execute('update runtime_states set runtime_environment_digest=?,environment_digest=?,variable_names_json=?,updated_at=? where deployment_id=?',(runtime_digest,environment_digest,json.dumps(effective_names,sort_keys=True,separators=(',',':')),now,deployment_id))
        connection.commit();connection.close()
        for service in sorted(service_names):docker('rm',backup_names[service],timeout=60,check=False)
        return {'ok':True,'deploymentId':deployment_id,'deployment_id':deployment_id,'environment':environment,'changedServices':sorted(service_names),'deploymentIdentityPreserved':True,'snapshotPreserved':True,'volumesPreserved':True,'containersRecreated':True,'idempotent':False,'secretValuesIncluded':False}
    except Exception:
        for name in created:docker('rm','-f',name,timeout=60,check=False)
        for service in sorted(service_names):
            if docker('inspect',backup_names[service],timeout=20,check=False).returncode==0:
                docker('rename',backup_names[service],old_names[service],timeout=30,check=False);docker('start',old_names[service],timeout=60,check=False)
        raise


def _deployment_container_identity_digest(row:sqlite3.Row)->str:
    services=json.loads(row['services_json'] or '[]');pairs=[]
    for item in services:
        name=str(item.get('container_name') or '')
        rows=_json_rows(docker('inspect',name,timeout=30,check=False))
        if not rows:raise DeploymentError('deployment_container_missing','Container do deployment não foi localizado.',409,{'container':name})
        state=rows[0].get('State') or {}
        if not state.get('Running'):raise DeploymentError('deployment_container_not_running','Container do deployment não está em execução.',409,{'container':name,'status':state.get('Status')})
        health=(state.get('Health') or {}).get('Status')
        if health and health!='healthy':raise DeploymentError('deployment_container_unhealthy','Container do deployment não está saudável.',409,{'container':name,'health':health})
        pairs.append((name,str(rows[0].get('Id') or '')))
    if not pairs:raise DeploymentError('deployment_services_missing','Deployment não possui containers para promoção.',409)
    return hashlib.sha256(canonical(sorted(pairs))).hexdigest()


def promote_compose_deployment(payload:Any)->dict:
    if not isinstance(payload,dict) or set(payload)!={'project_slug','deployment_id','snapshot_id','snapshot_digest'}:raise DeploymentError('invalid_promotion_request','Pedido de promoção Compose inválido.',400)
    slug=str(payload.get('project_slug') or '');deployment_id=str(payload.get('deployment_id') or '');snapshot_id=str(payload.get('snapshot_id') or '');snapshot_digest=str(payload.get('snapshot_digest') or '')
    if not SLUG_RE.fullmatch(slug) or not DEPLOYMENT_RE.fullmatch(deployment_id) or not COMPOSE_SNAPSHOT_RE.fullmatch(snapshot_id) or not SHA_RE.fullmatch(snapshot_digest):raise DeploymentError('invalid_promotion_request','Identidade da promoção Compose inválida.',400)
    connection=db();row=connection.execute('select * from deployments where deployment_id=?',(deployment_id,)).fetchone();connection.close()
    if not row:raise DeploymentError('deployment_not_found','Homologação não encontrada.',404)
    if str(row['project_slug'])!=slug or str(row['snapshot_id'] or '')!=snapshot_id or not hmac.compare_digest(str(row['build_plan_digest'] or ''),snapshot_digest):raise DeploymentError('promotion_identity_mismatch','Homologação não corresponde ao snapshot aprovado.',409)
    snapshot=compose_snapshot_status(snapshot_id)
    if not hmac.compare_digest(str(snapshot.get('snapshot_digest') or ''),snapshot_digest):raise DeploymentError('promotion_snapshot_digest_mismatch','Digest do snapshot homologado divergiu.',409)
    if str(row['environment'])=='production' and str(row['status'])=='running':
        digest=_deployment_container_identity_digest(row)
        return {'ok':True,'deployment_id':deployment_id,'project_slug':slug,'from_environment':'homologation','environment':'production','snapshot_id':snapshot_id,'snapshot_digest':snapshot_digest,'containerIdentityDigest':digest,'containerIdsPreserved':True,'containersRecreated':False,'sameHomologatedDeployment':True,'idempotent':True,'secretValuesIncluded':False}
    if str(row['environment'])!='homologation' or str(row['status'])!='running':raise DeploymentError('promotion_requires_running_homologation','Promoção exige a Homologação original em execução.',409,{'environment':row['environment'],'status':row['status']})
    before=_deployment_container_identity_digest(row);now=int(time.time())
    connection=db()
    try:
        connection.execute('begin immediate')
        hstate=connection.execute('select * from runtime_states where project_slug=? and environment=?',(slug,'homologation')).fetchone()
        updated=connection.execute("update deployments set environment='production',updated_at=? where deployment_id=? and environment='homologation' and status='running'",(now,deployment_id)).rowcount
        if updated!=1:raise DeploymentError('promotion_concurrent_change','Homologação mudou durante a promoção.',409)
        if hstate and str(hstate['deployment_id'])==deployment_id:
            connection.execute("update runtime_states set status='promoted',updated_at=? where project_slug=? and environment='homologation'",(now,slug))
            sql="insert into runtime_states(project_slug,environment,deployment_id,status,config_revision,config_digest,toolchain_digest,build_environment_digest,runtime_environment_digest,environment_digest,build_job_id,variable_names_json,updated_at) values(?,?,?,?,?,?,?,?,?,?,?,?,?) on conflict(project_slug,environment) do update set deployment_id=excluded.deployment_id,status=excluded.status,config_revision=excluded.config_revision,config_digest=excluded.config_digest,toolchain_digest=excluded.toolchain_digest,build_environment_digest=excluded.build_environment_digest,runtime_environment_digest=excluded.runtime_environment_digest,environment_digest=excluded.environment_digest,build_job_id=excluded.build_job_id,variable_names_json=excluded.variable_names_json,updated_at=excluded.updated_at"
            connection.execute(sql,(slug,'production',deployment_id,'running',int(hstate['config_revision']),str(hstate['config_digest']),str(hstate['toolchain_digest']),str(hstate['build_environment_digest']),str(hstate['runtime_environment_digest']),str(hstate['environment_digest']),str(hstate['build_job_id']),str(hstate['variable_names_json']),now))
        connection.execute('insert into deployment_promotions(deployment_id,project_slug,from_environment,to_environment,snapshot_id,container_identity_digest,promoted_at) values(?,?,?,?,?,?,?)',(deployment_id,slug,'homologation','production',snapshot_id,before,now))
        connection.commit()
    except Exception:
        connection.rollback();connection.close();raise
    connection.close();connection=db();after_row=connection.execute('select * from deployments where deployment_id=?',(deployment_id,)).fetchone();connection.close();after=_deployment_container_identity_digest(after_row)
    if not hmac.compare_digest(before,after):raise DeploymentError('promotion_container_identity_changed','A promoção alterou a identidade dos containers homologados.',502)
    return {'ok':True,'deployment_id':deployment_id,'project_slug':slug,'from_environment':'homologation','environment':'production','snapshot_id':snapshot_id,'snapshot_digest':snapshot_digest,'containerIdentityDigest':after,'containerIdsPreserved':True,'containersRecreated':False,'sameHomologatedDeployment':True,'promoted_at':now,'idempotent':False,'secretValuesIncluded':False}


def deactivate_publication_bridges(payload:Any)->dict:
    if not isinstance(payload,dict) or set(payload)!={'project_slug','deployment_id','stage'}:raise DeploymentError('invalid_bridge_deactivation_request','Pedido de desativação de bridge inválido.',400)
    slug=str(payload.get('project_slug') or '');deployment_id=str(payload.get('deployment_id') or '');stage=str(payload.get('stage') or '')
    if not SLUG_RE.fullmatch(slug) or not DEPLOYMENT_RE.fullmatch(deployment_id) or stage not in {'homologation','publication'}:raise DeploymentError('invalid_bridge_deactivation_request','Identidade do bridge inválida.',400)
    names=docker('ps','-a','--filter','label=org.cloudiff.publication-bridge=true','--filter',f'label=org.cloudiff.project={slug}','--filter',f'label=org.cloudiff.deployment={deployment_id}','--filter',f'label=org.cloudiff.stage={stage}','--format','{{.Names}}',check=False).stdout.splitlines();stopped=[]
    for name in names:
        if docker('stop',name,timeout=30,check=False).returncode==0:stopped.append(name)
    return {'ok':True,'project_slug':slug,'deployment_id':deployment_id,'stage':stage,'bridgesStopped':sorted(stopped),'containersRecreated':False,'secretValuesIncluded':False}


def deactivate_deployment(payload:Any)->dict:
    if not isinstance(payload,dict) or set(payload)!={'project_slug','deployment_id','reason'}:raise DeploymentError('invalid_deactivation_request','Pedido de desativação inválido.',400)
    slug=str(payload.get('project_slug') or '');deployment_id=str(payload.get('deployment_id') or '');reason=str(payload.get('reason') or '')[:160]
    if not SLUG_RE.fullmatch(slug) or not DEPLOYMENT_RE.fullmatch(deployment_id) or not reason:raise DeploymentError('invalid_deactivation_request','Identidade da desativação inválida.',400)
    connection=db();row=connection.execute('select * from deployments where deployment_id=?',(deployment_id,)).fetchone();connection.close()
    if not row:raise DeploymentError('deployment_not_found','Deployment não encontrado.',404)
    if str(row['project_slug'])!=slug:raise DeploymentError('deployment_project_mismatch','Deployment pertence a outro projeto.',409)
    if str(row['status'])=='inactive':return {'ok':True,'project_slug':slug,'deployment_id':deployment_id,'status':'inactive','idempotent':True,'resourcesPreserved':True,'secretValuesIncluded':False}
    services=json.loads(row['services_json'] or '[]');bridges=docker('ps','-a','--filter','label=org.cloudiff.publication-bridge=true','--filter',f'label=org.cloudiff.deployment={deployment_id}','--format','{{.Names}}',check=False).stdout.splitlines();stopped_bridges=[];stopped_services=[];external_dependencies=sorted({str(name) for item in services for name in (item.get('external_dependency_containers') or []) if str(name)})
    for name in bridges:
        if docker('stop',name,timeout=30,check=False).returncode==0:stopped_bridges.append(name)
    for item in services:
        name=str(item.get('container_name') or '')
        if name and docker('stop',name,timeout=60,check=False).returncode==0:stopped_services.append(name)
    now=int(time.time());connection=db();connection.execute("update deployments set status='inactive',error_json=?,updated_at=? where deployment_id=?",(json.dumps({'reason':reason},ensure_ascii=False,separators=(',',':')),now,deployment_id));connection.execute("update runtime_states set status='inactive',updated_at=? where deployment_id=?",(now,deployment_id));connection.commit();connection.close()
    return {'ok':True,'project_slug':slug,'deployment_id':deployment_id,'status':'inactive','servicesStopped':sorted(stopped_services),'bridgesStopped':sorted(stopped_bridges),'externalDependenciesUntouched':external_dependencies,'resourcesPreserved':True,'volumesRemoved':0,'containersRemoved':0,'secretValuesIncluded':False}


def reactivate_deployment(payload:Any)->dict:
    allowed={'project_slug','deployment_id','environment_digest','trace_id'}
    if not isinstance(payload,dict) or not set(payload).issubset(allowed) or not {'project_slug','deployment_id'}.issubset(payload):
        raise DeploymentError('invalid_reactivation_request','Pedido de reativação inválido.',400)
    slug=str(payload.get('project_slug') or '').strip().lower();deployment_id=str(payload.get('deployment_id') or '').strip()
    if not SLUG_RE.fullmatch(slug) or not DEPLOYMENT_RE.fullmatch(deployment_id):
        raise DeploymentError('invalid_reactivation_request','Identidade da reativação inválida.',400)
    connection=db();row=connection.execute('select * from deployments where deployment_id=?',(deployment_id,)).fetchone();connection.close()
    if not row:raise DeploymentError('deployment_not_found','Deployment não encontrado.',404)
    if str(row['project_slug'])!=slug:raise DeploymentError('deployment_project_mismatch','Deployment pertence a outro projeto.',409)
    if str(row['environment'])!='production':raise DeploymentError('deployment_environment_mismatch','Somente publicação histórica de Produção pode ser reativada.',409)
    services=json.loads(row['services_json'] or '[]')
    names=[str(item.get('container_name') or '') for item in services]
    external=sorted({str(name) for item in services for name in (item.get('external_dependency_containers') or []) if str(name)})
    managed=[str(name) for item in services for name in (item.get('dependency_containers') or [])]
    restart_names=sorted({name for name in names+managed if name})
    if not restart_names:raise DeploymentError('deployment_resources_missing','Deployment sem containers registrados.',409)
    existing=set(docker('ps','-a','--format','{{.Names}}',check=False).stdout.splitlines())
    missing=[name for name in restart_names+external if name not in existing]
    if missing:raise DeploymentError('deployment_resources_missing','Containers da publicação histórica não existem mais.',409,{'missing':missing})
    for name in external:
        rows=_json_rows(docker('inspect',name,timeout=30,check=False))
        if not rows or not (rows[0].get('State') or {}).get('Running'):
            raise DeploymentError('external_dependency_not_running','A dependência externa não está em execução.',409,{'container':name})
    started=[]
    for name in restart_names:
        if docker('start',name,timeout=90,check=False).returncode==0:started.append(name)
    deadline=time.time()+150;pending=list(restart_names)
    while pending and time.time()<deadline:
        pending=[name for name in pending if docker('inspect','-f','{{.State.Status}}',name,check=False).stdout.strip()!='running']
        if pending:time.sleep(2)
    if pending:raise DeploymentError('deployment_reactivation_timeout','Containers não voltaram a executar.',503,{'pending':sorted(pending)})
    network=network_name(deployment_id)
    external_connected=[]
    for name in external:
        if docker('network','connect',network,name,timeout=30,check=False).returncode==0:external_connected.append(name)
    now=int(time.time());connection=db()
    connection.execute("update deployments set status='running',error_json='',updated_at=? where deployment_id=?",(now,deployment_id))
    try:connection.execute("update runtime_states set status='running',updated_at=? where deployment_id=?",(now,deployment_id))
    except Exception:pass
    connection.commit();connection.close()
    return {'ok':True,'project_slug':slug,'deployment_id':deployment_id,'status':'running','environment':str(row['environment']),'snapshot_id':str(row['snapshot_id']),'servicesStarted':started,'externalDependenciesConnected':sorted(external_connected),'externalDependenciesUntouched':external,'containersRecreated':False,'volumesPreserved':True,'secretValuesIncluded':False}


def rehydrate_historical_deployment(payload:Any)->dict:
    allowed={'deployment_id','project_slug','snapshot_id','snapshot_digest','historical_environment_digest','trace_id'}
    if not isinstance(payload,dict) or not set(payload).issubset(allowed) or not {'deployment_id','project_slug','snapshot_id','snapshot_digest','historical_environment_digest'}.issubset(payload):
        raise DeploymentError('invalid_rehydration_request','Pedido de reidratação inválido.',400)
    deployment_id=str(payload.get('deployment_id') or '');slug=str(payload.get('project_slug') or '').strip().lower()
    snapshot_id=str(payload.get('snapshot_id') or '');snapshot_digest=str(payload.get('snapshot_digest') or '').lower();hist_digest=str(payload.get('historical_environment_digest') or '').lower()
    if not DEPLOYMENT_RE.fullmatch(deployment_id) or not SLUG_RE.fullmatch(slug) or not COMPOSE_SNAPSHOT_RE.fullmatch(snapshot_id) or not SHA_RE.fullmatch(snapshot_digest) or not SHA_RE.fullmatch(hist_digest):
        raise DeploymentError('invalid_rehydration_request','Identidade da reidratação inválida.',400)
    snapshot=compose_snapshot_status(snapshot_id)
    if str(snapshot.get('project_slug'))!=slug:raise DeploymentError('compose_snapshot_project_mismatch','Snapshot pertence a outro projeto.',409)
    if not hmac.compare_digest(str(snapshot.get('snapshot_digest') or ''),snapshot_digest):raise DeploymentError('compose_snapshot_digest_mismatch','Digest do snapshot divergiu.',409)
    if str(snapshot.get('status') or '')!='ready':raise DeploymentError('compose_snapshot_not_ready','Snapshot não está pronto.',409)
    root=COMPOSE_SNAPSHOT_ROOT/snapshot_id
    if not (root/'private-spec.json').is_file() or not (root/'manifest.json').is_file():
        raise DeploymentError('compose_snapshot_artifacts_missing','Artefatos do snapshot foram removidos.',409)
    connection=db()
    row=connection.execute('select * from deployments where deployment_id=?',(deployment_id,)).fetchone()
    hist=connection.execute("select * from deployments where project_slug=? and snapshot_id=? order by updated_at desc limit 1",(slug,snapshot_id)).fetchone()
    connection.close()
    def contract(recreated=False):
        return {'ok':True,'deployment_id':deployment_id,'project_slug':slug,'snapshot_id':snapshot_id,'snapshot_digest':snapshot_digest,'environment':'production','rehydratedThroughHomologation':True,'containersRecreated':recreated,'volumesPreserved':True,'secretValuesIncluded':False}
    if row:
        reactivate_deployment({'project_slug':slug,'deployment_id':deployment_id,'environment_digest':hist_digest,'trace_id':'rehydrate-idempotent'})
        if str(row['environment'])!='production':
            promote_compose_deployment({'project_slug':slug,'deployment_id':deployment_id,'snapshot_id':snapshot_id,'snapshot_digest':snapshot_digest})
        result=contract();result['idempotent']=True;return result
    if not hist:raise DeploymentError('historical_deployment_not_found','Deployment histórico de referência não encontrado.',404)
    network=network_name(deployment_id)
    probe_net=docker('network','inspect','-f','{{len .Containers}}',network,check=False)
    if probe_net.returncode==0 and str(probe_net.stdout or '').strip()=='0':
        docker('network','rm',network,timeout=30,check=False)
    empty={}
    deployed=deploy_compose_snapshot({'deployment_id':deployment_id,'project_slug':slug,'environment':'homologation','deployment_plan_digest':str(hist['plan_digest']),'config_revision':int(hist['config_revision']),'config_digest':str(hist['config_digest']),'toolchain_digest':str(hist['toolchain_digest']),'routes':json.loads(hist['routes_json'] or '[]'),'variables':empty,'variables_digest':hashlib.sha256(canonical(empty)).hexdigest(),'snapshot_id':snapshot_id,'source_digest':str(snapshot.get('source_digest') or ''),'source_commit':str(snapshot.get('source_commit') or '')})
    promote_compose_deployment({'project_slug':slug,'deployment_id':deployment_id,'snapshot_id':snapshot_id,'snapshot_digest':snapshot_digest})
    result=contract(True);result['sourceKind']=str(snapshot.get('source_kind') or '');result['services']=len(deployed.get('services') or []);return result


def rehydrate_historical_application(payload:Any)->dict:
    allowed={'deployment_id','project_slug','snapshot_id','snapshot_digest','historical_environment_digest','current_deployment_id','current_environment_digest','restore_mode','application_service','current_database_service','trace_id'}
    required={'deployment_id','project_slug','snapshot_id','snapshot_digest','historical_environment_digest','current_deployment_id','current_environment_digest','restore_mode','application_service','current_database_service'}
    if not isinstance(payload,dict) or not set(payload).issubset(allowed) or not required.issubset(payload):
        raise DeploymentError('invalid_application_rehydration_request','Pedido de reidratação da aplicação inválido.',400)
    deployment_id=str(payload.get('deployment_id') or '');slug=str(payload.get('project_slug') or '').strip().lower();snapshot_id=str(payload.get('snapshot_id') or '')
    snapshot_digest=str(payload.get('snapshot_digest') or '').lower();historical_digest=str(payload.get('historical_environment_digest') or '').lower()
    current_deployment_id=str(payload.get('current_deployment_id') or '');current_digest=str(payload.get('current_environment_digest') or '').lower()
    restore_mode=str(payload.get('restore_mode') or '');app_service=str(payload.get('application_service') or '');db_service=str(payload.get('current_database_service') or '')
    if restore_mode!='application_only_current_database':raise DeploymentError('invalid_restore_mode','A reidratação histórica deve usar somente a aplicação com o banco atual.',409)
    if not DEPLOYMENT_RE.fullmatch(deployment_id) or not DEPLOYMENT_RE.fullmatch(current_deployment_id) or deployment_id==current_deployment_id or not SLUG_RE.fullmatch(slug) or not COMPOSE_SNAPSHOT_RE.fullmatch(snapshot_id) or not SHA_RE.fullmatch(snapshot_digest) or not SHA_RE.fullmatch(historical_digest) or not SHA_RE.fullmatch(current_digest) or not SERVICE_RE.fullmatch(app_service) or not SERVICE_RE.fullmatch(db_service) or app_service==db_service:
        raise DeploymentError('invalid_application_rehydration_request','Identidade da reidratação da aplicação inválida.',400)
    snapshot=compose_snapshot_status(snapshot_id)
    if str(snapshot.get('project_slug') or '')!=slug:raise DeploymentError('compose_snapshot_project_mismatch','Snapshot pertence a outro projeto.',409)
    if not hmac.compare_digest(str(snapshot.get('snapshot_digest') or ''),snapshot_digest):raise DeploymentError('compose_snapshot_digest_mismatch','Digest do snapshot divergiu.',409)
    if str(snapshot.get('status') or '')!='ready':raise DeploymentError('compose_snapshot_not_ready','Snapshot não está pronto.',409)
    root=COMPOSE_SNAPSHOT_ROOT/snapshot_id;private_path=root/'private-spec.json';manifest_path=root/'manifest.json'
    if not private_path.is_file() or not manifest_path.is_file() or _sha_file(private_path)!=str(json.loads(manifest_path.read_text()).get('private_spec_sha256') or ''):
        raise DeploymentError('compose_snapshot_private_spec_invalid','Snapshot privado não confere.',409)
    private=json.loads(private_path.read_text());specs=[item for item in (private.get('services') or []) if str(item.get('service') or '')==app_service]
    if len(specs)!=1 or str(snapshot.get('edge_service') or '')!=app_service:raise DeploymentError('historical_application_service_missing','Snapshot não possui uma única aplicação de borda compatível.',409)
    app_spec=specs[0]
    if any(str(item.get('type') or '')=='volume' for item in (app_spec.get('mounts') or [])):
        raise DeploymentError('application_only_volume_forbidden','A reidratação app-only não restaura volumes históricos.',409)
    connection=db();existing=connection.execute('select * from deployments where deployment_id=?',(deployment_id,)).fetchone();current=connection.execute('select * from deployments where deployment_id=?',(current_deployment_id,)).fetchone();runtime=connection.execute("select * from runtime_states where project_slug=? and environment='production'",(slug,)).fetchone();historical=connection.execute("select * from deployments where project_slug=? and snapshot_id=? order by updated_at desc limit 1",(slug,snapshot_id)).fetchone();connection.close()
    if existing:
        if str(existing['status'])=='running' and str(existing['project_slug'])==slug and str(existing['snapshot_id'] or '')==snapshot_id:
            result=row_to_status(existing);result.update({'idempotent':True,'applicationOnly':True,'currentDatabaseReused':True,'historicalDatabaseRestored':False,'volumesCreated':0});return result
        if str(existing['status'])!='running' and str(existing['project_slug'])==slug and str(existing['snapshot_id'] or '')==snapshot_id:
            previous_services=json.loads(existing['services_json'] or '[]')
            previous_external=[name for item in previous_services for name in (item.get('external_dependency_containers') or []) if name]
            cleanup_resources(deployment_id,previous_external)
            stale=db();stale.execute('begin immediate');stale.execute('delete from runtime_states where deployment_id=?',(deployment_id,));stale.execute('delete from deployments where deployment_id=?',(deployment_id,));stale.commit();stale.close()
            historical=None
        else:
            raise DeploymentError('deployment_id_conflict','deployment_id já foi usado por outro runtime.',409)
    if existing and str(existing['snapshot_id'] or '')==snapshot_id:historical=existing
    if not historical or not hmac.compare_digest(str(historical['variables_digest'] or ''),historical_digest):raise DeploymentError('historical_environment_digest_mismatch','Digest histórico não corresponde ao deployment preservado.',409)
    if not current or str(current['project_slug'])!=slug or str(current['environment'])!='production' or str(current['status'])!='running' or not runtime or str(runtime['deployment_id'])!=current_deployment_id:
        raise DeploymentError('current_production_mismatch','O deployment informado não é a Produção atual.',409)
    if not hmac.compare_digest(str(runtime['environment_digest'] or ''),current_digest):raise DeploymentError('current_environment_digest_mismatch','Digest do ambiente atual divergiu.',409)
    current_services=json.loads(current['services_json'] or '[]');current_app=next((item for item in current_services if str(item.get('service') or '')==app_service),None);current_db=next((item for item in current_services if str(item.get('service') or '')==db_service),None)
    if not current_db:raise DeploymentError('current_database_service_missing','Serviço de banco atual não foi encontrado.',409)
    if not current_app:raise DeploymentError('current_application_service_missing','Aplicação atual não foi encontrada.',409)
    current_app_name=str(current_app.get('container_name') or '');current_db_name=str(current_db.get('container_name') or '');current_network=network_name(current_deployment_id);network=network_name(deployment_id);egress=egress_network_name(deployment_id)
    app_rows=_json_rows(docker('inspect',current_app_name,timeout=30,check=False));db_rows=_json_rows(docker('inspect',current_db_name,timeout=30,check=False))
    if not app_rows:raise DeploymentError('current_application_not_running','Aplicação atual não está disponível.',409)
    if not db_rows:raise DeploymentError('current_database_not_running','Banco atual não está disponível.',409)
    app_state=app_rows[0].get('State') or {};db_state=db_rows[0].get('State') or {};db_health=(db_state.get('Health') or {}).get('Status')
    if not app_state.get('Running'):raise DeploymentError('current_application_not_running','Aplicação atual não está em execução.',409)
    if not db_state.get('Running'):raise DeploymentError('current_database_not_running','Banco atual não está em execução.',409)
    if db_health and db_health!='healthy':raise DeploymentError('current_database_unhealthy','Banco atual não está saudável.',409)
    db_network=(db_rows[0].get('NetworkSettings') or {}).get('Networks') or {};aliases=set(str(x) for x in ((db_network.get(current_network) or {}).get('Aliases') or []))
    if db_service not in aliases:raise DeploymentError('current_database_alias_missing','Banco atual não possui o alias contratado.',409)
    current_env={}
    for item in ((app_rows[0].get('Config') or {}).get('Env') or []):
        if '=' in str(item):key,value=str(item).split('=',1);current_env[key]=value
    required_env={'DB_HOST','DB_NAME','DB_USER','DB_PASS'}
    if not required_env.issubset(current_env):raise DeploymentError('current_application_environment_incomplete','Ambiente atual da aplicação está incompleto.',409,{'missing':sorted(required_env-set(current_env))})
    probe=docker('network','inspect','-f','{{len .Containers}}',network,check=False)
    if probe.returncode==0:
        if str(probe.stdout or '').strip()!='0':raise DeploymentError('application_rehydration_network_busy','Rede da reidratação já possui containers.',409)
        docker('network','rm',network,timeout=30,check=False)
    runtime_root=COMPOSE_RUNTIME_ROOT/deployment_id;runtime_service=runtime_root/app_service;runtime_service.mkdir(parents=True,exist_ok=True);os.chmod(runtime_root,0o700)
    created=[];dependency_connected=False;app_name=container_name(deployment_id,app_service)
    try:
        docker('network','create','--internal','--label',f'org.cloudiff.deployment={deployment_id}','--label','org.cloudiff.environment=production','--label',f'org.cloudiff.project={slug}',network,timeout=30)
        if bool(app_spec.get('requires_egress')):docker('network','create','--label',f'org.cloudiff.deployment={deployment_id}','--label','org.cloudiff.environment=production','--label',f'org.cloudiff.project={slug}',egress,timeout=30)
        docker('network','connect','--alias',db_service,network,current_db_name,timeout=30);dependency_connected=True
        mount_args=[]
        for index,mount in enumerate(app_spec.get('mounts') or []):
            archive=root/str(mount.get('archive') or '');dest=str(mount.get('destination') or '');kind=str(mount.get('type') or '');rw=bool(mount.get('rw'))
            if kind!='bind':raise DeploymentError('application_only_mount_unsupported','A aplicação histórica possui mount incompatível.',409,{'destination':dest,'type':kind})
            target=runtime_service/f'bind-{index}';_extract_tar(archive,target);source=target/str(mount.get('source_name') or '')
            if not source.exists():raise DeploymentError('compose_snapshot_restore_failed','Bind restaurado não existe.',502,{'service':app_service,'destination':dest})
            mount_args.extend(['--mount',f'type=bind,src={source},dst={dest}'+('' if rw else ',readonly')])
        rootfs=app_spec.get('rootfs') or {};rootfs_archive=root/str(rootfs.get('archive') or '');snapshot_image_id,snapshot_image_ref=_snapshot_rootfs_image(snapshot_id,app_service,rootfs_archive,str(rootfs.get('sha256') or ''))
        current_env.update({'CLOUDIF_PROJECT_SLUG':slug,'CLOUDIF_ENVIRONMENT':'production','CLOUDIF_DEPLOYMENT_ID':deployment_id,'CLOUDIF_SERVICE':app_service,'CLOUDIF_COMPOSE_SNAPSHOT_ID':snapshot_id})
        path=env_file(deployment_id,app_service,current_env)
        command=['create','--name',app_name,'--network',network,'--network-alias',app_service,'--restart','unless-stopped','--env-file',str(path),'--label',f'org.cloudiff.deployment={deployment_id}','--label','org.cloudiff.environment=production','--label',f'org.cloudiff.project={slug}','--label',f'org.cloudiff.service={app_service}','--label',f'org.cloudiff.snapshot={snapshot_id}','--label',f'org.cloudiff.current-database-deployment={current_deployment_id}']
        if app_spec.get('read_only'):command.append('--read-only')
        user=str(app_spec.get('user') or '')
        if user:command.extend(['--user',user])
        workdir=str(app_spec.get('working_dir') or '')
        if workdir:command.extend(['--workdir',workdir])
        for cap in app_spec.get('cap_add') or []:command.extend(['--cap-add',str(cap)])
        for cap in app_spec.get('cap_drop') or []:command.extend(['--cap-drop',str(cap)])
        for opt in app_spec.get('security_opt') or []:
            if str(opt):command.extend(['--security-opt',str(opt)])
        command.extend(_health_options(app_spec.get('healthcheck') or {}));command.extend(mount_args)
        entry=[str(x) for x in (app_spec.get('entrypoint') or [])];cmd=[str(x) for x in (app_spec.get('cmd') or [])]
        if entry:command.extend(['--entrypoint',entry[0]])
        command.append(snapshot_image_ref)
        if entry:command.extend(entry[1:])
        command.extend(cmd)
        try:container_id=docker(*command,timeout=900).stdout.strip()
        finally:path.unlink(missing_ok=True)
        if app_spec.get('requires_egress'):docker('network','connect','--alias',app_service,egress,app_name,timeout=30)
        created.append(app_name);docker('start',app_name,timeout=60)
        deadline=time.time()+900;last='not-ready'
        while time.time()<deadline:
            ready,last=_compose_container_ready(app_name)
            if ready:break
            time.sleep(2)
        else:raise DeploymentError('application_rehydration_health_failed','Aplicação histórica não ficou saudável.',409,{'status':last})
        service={'service':app_service,'container_name':app_name,'container_id':container_id,'image_id':snapshot_image_id,'source_image_id':str(app_spec.get('image_id') or ''),'snapshot_id':snapshot_id,'port':int(snapshot.get('edge_port') or 0),'healthcheck':'/','requires_egress':bool(app_spec.get('requires_egress')),'variable_names':sorted(current_env),'external_dependency_containers':[current_db_name],'current_database_deployment_id':current_deployment_id}
        now=int(time.time());routes=json.loads(historical['routes_json'] or '[]') or [{'pathPrefix':'/','service':app_service,'stripPrefix':False}]
        connection=db();connection.execute('insert into deployments(deployment_id,project_slug,environment,build_job_id,plan_digest,build_plan_digest,config_revision,config_digest,toolchain_digest,archive_sha256,variables_digest,status,services_json,routes_json,error_json,created_at,updated_at,snapshot_id) values(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)',(deployment_id,slug,'production',snapshot_id,str(historical['plan_digest']),snapshot_digest,int(current['config_revision']),str(current['config_digest']),str(current['toolchain_digest']),snapshot_digest,current_digest,'running',json.dumps([service],separators=(',',':')),json.dumps(routes,separators=(',',':')),'{}',now,now,snapshot_id));connection.commit();connection.close()
        return {'ok':True,'deployment_id':deployment_id,'project_slug':slug,'environment':'production','snapshot_id':snapshot_id,'snapshot_digest':snapshot_digest,'artifact_image_id':'sha256:'+snapshot_digest,'source_commit':str(snapshot.get('source_commit') or ''),'status':'running','services':1,'applicationOnly':True,'currentDatabaseReused':True,'historicalDatabaseRestored':False,'currentDatabaseDeploymentId':current_deployment_id,'volumesCreated':0,'containersRecreated':True,'volumesPreserved':True,'secretValuesIncluded':False}
    except Exception:
        cleanup_resources(deployment_id,[current_db_name] if dependency_connected else []);raise

def deploy_compose_snapshot(payload:Any)->dict:
    if not isinstance(payload,dict):raise DeploymentError('invalid_request','Pedido Compose inválido.',400)
    required={'deployment_id','project_slug','environment','deployment_plan_digest','config_revision','config_digest','toolchain_digest','routes','variables','variables_digest'}
    if not required.issubset(payload):raise DeploymentError('required_field_missing','Campos obrigatórios estão ausentes.',400,{'missing':sorted(required-set(payload))})
    deployment_id=str(payload.get('deployment_id') or '');slug=str(payload.get('project_slug') or '');environment=str(payload.get('environment') or '');plan=str(payload.get('deployment_plan_digest') or '').lower();snapshot_id=str(payload.get('snapshot_id') or '');source_digest=str(payload.get('source_digest') or '');source_commit=str(payload.get('source_commit') or '')
    if not DEPLOYMENT_RE.fullmatch(deployment_id) or not SLUG_RE.fullmatch(slug) or environment not in ENVIRONMENTS or not SHA_RE.fullmatch(plan):raise DeploymentError('invalid_request','Identidade do deploy Compose inválida.',400)
    if environment=='production':raise DeploymentError('compose_production_requires_homologation_promotion','Produção exige promoção da própria Homologação; o snapshot não pode ser recriado.',409)
    config_revision=int(payload.get('config_revision') or 0);config_digest=str(payload.get('config_digest') or '');toolchain_digest=str(payload.get('toolchain_digest') or '')
    if config_revision<1 or not SHA_RE.fullmatch(config_digest) or not SHA_RE.fullmatch(toolchain_digest):raise DeploymentError('invalid_digest','Configuração do deploy Compose inválida.',400)
    variables=payload.get('variables') or {}
    if not isinstance(variables,dict):raise DeploymentError('invalid_variables','Variáveis inválidas.',400)
    variables_digest=str(payload.get('variables_digest') or '')
    if not SHA_RE.fullmatch(variables_digest) or not hmac.compare_digest(hashlib.sha256(canonical(variables)).hexdigest(),variables_digest):raise DeploymentError('variables_digest_mismatch','As variáveis mudaram após o plano.',409)
    stage_identity=payload.get('stage_identity') if isinstance(payload.get('stage_identity'),dict) else {}
    if stage_identity:
        if set(stage_identity)!={'public_number','stage','number'}:raise DeploymentError('invalid_stage_identity','Identidade pública do estágio inválida.',400)
        try:stage_public_number=int(stage_identity.get('public_number') or 0);stage_number=int(stage_identity.get('number') or 0)
        except Exception:raise DeploymentError('invalid_stage_identity','Identidade pública do estágio inválida.',400)
        stage_name=str(stage_identity.get('stage') or '').strip().lower()
        if not (1<=stage_public_number<=999999999 and 1<=stage_number<=999999 and stage_name=='homologation' and environment=='homologation'):raise DeploymentError('invalid_stage_identity','Identidade pública do estágio inválida.',400)
    else:stage_public_number=0;stage_number=0;stage_name=''
    connection=db();existing=connection.execute('select * from deployments where deployment_id=?',(deployment_id,)).fetchone();connection.close()
    if existing:
        if str(existing['plan_digest'])==plan and str(existing['status'])=='running':result=status_deployment(deployment_id);result['idempotent']=True;return result
        raise DeploymentError('deployment_id_conflict','deployment_id já foi usado por outro plano.',409)
    if snapshot_id:
        snapshot=compose_snapshot_status(snapshot_id)
        if snapshot['project_slug']!=slug:raise DeploymentError('compose_snapshot_project_mismatch','Snapshot pertence a outro projeto.',409)
    else:
        if environment!='homologation':raise DeploymentError('compose_snapshot_required','Produção exige snapshot homologado existente.',409)
        snapshot=create_compose_snapshot(slug,source_digest,deployment_id,source_commit)
        snapshot_id=snapshot['snapshot_id']
    root=COMPOSE_SNAPSHOT_ROOT/snapshot_id;private_path=root/'private-spec.json'
    if not private_path.is_file() or _sha_file(private_path)!=json.loads((root/'manifest.json').read_text()).get('private_spec_sha256'):raise DeploymentError('compose_snapshot_private_spec_invalid','Snapshot privado não confere.',409)
    private=json.loads(private_path.read_text());network=network_name(deployment_id);runtime_root=COMPOSE_RUNTIME_ROOT/deployment_id
    runtime_root.mkdir(parents=True,exist_ok=True);os.chmod(runtime_root,0o700)
    docker('network','create','--internal','--label',f'org.cloudiff.deployment={deployment_id}','--label',f'org.cloudiff.environment={environment}','--label',f'org.cloudiff.project={slug}',network,timeout=30)
    needs_egress=any(bool(item.get('requires_egress')) for item in (private.get('services') or []));egress=egress_network_name(deployment_id)
    if needs_egress:docker('network','create','--label',f'org.cloudiff.deployment={deployment_id}','--label',f'org.cloudiff.environment={environment}','--label',f'org.cloudiff.project={slug}',egress,timeout=30)
    services=[];created=[]
    try:
        for spec in private.get('services') or []:
            service=str(spec.get('service') or '');name=container_name(deployment_id,service);mount_args=[];runtime_service=runtime_root/service;runtime_service.mkdir(parents=True,exist_ok=True)
            for index,mount in enumerate(spec.get('mounts') or []):
                archive=root/str(mount['archive']);dest=str(mount['destination']);rw=bool(mount.get('rw'));kind=str(mount['type'])
                if kind=='volume':
                    volume=f'cloudif-vol-{deployment_id[4:]}-{service}-{index}';args=['volume','create','--label',f'org.cloudiff.deployment={deployment_id}','--label',f'org.cloudiff.project={slug}','--label',f'org.cloudiff.snapshot={snapshot_id}',volume];docker(*args,timeout=30);_restore_volume_archive(archive,volume);mount_args.extend(['--mount',f'type=volume,src={volume},dst={dest}'+('' if rw else ',readonly')])
                elif kind=='bind':
                    target=runtime_service/f'bind-{index}';_extract_tar(archive,target);source=target/str(mount.get('source_name') or '')
                    if not source.exists():raise DeploymentError('compose_snapshot_restore_failed','Bind restaurado não existe.',502,{'service':service,'destination':dest})
                    mount_args.extend(['--mount',f'type=bind,src={source},dst={dest}'+('' if rw else ',readonly')])
            rootfs=spec.get('rootfs') or {};rootfs_archive=root/str(rootfs.get('archive') or '');snapshot_image_id,snapshot_image_ref=_snapshot_rootfs_image(snapshot_id,service,rootfs_archive,str(rootfs.get('sha256') or ''))
            env={}
            for item in spec.get('environment') or []:
                if '=' in str(item):key,value=str(item).split('=',1);env[key]=value
            approved=_compose_effective_variables(variables,service)
            env.update(approved)
            if slug=='paperclip' and environment=='homologation' and stage_public_number and stage_number:
                h_host=f'{stage_public_number}-h{stage_number}-homologation.cloudiff.duckdns.org';stable_host=f'{stage_public_number}.cloudiff.duckdns.org'
                env.pop('PAPERCLIP_PUBLIC_URL',None);env['PAPERCLIP_AUTH_BASE_URL_MODE']='auto';env['PAPERCLIP_ALLOWED_HOSTNAMES']=h_host+','+stable_host
            env.update({'CLOUDIF_PROJECT_SLUG':slug,'CLOUDIF_ENVIRONMENT':environment,'CLOUDIF_DEPLOYMENT_ID':deployment_id,'CLOUDIF_SERVICE':service,'CLOUDIF_COMPOSE_SNAPSHOT_ID':snapshot_id})
            path=env_file(deployment_id,service,env)
            command=['create','--name',name,'--network',network,'--network-alias',service]
            for alias in sorted(set(str(x or '').strip() for x in (spec.get('network_aliases') or []))):
                if alias and alias!=service and re.fullmatch(r'[A-Za-z0-9][A-Za-z0-9_.-]{0,126}',alias):command.extend(['--network-alias',alias])
            command.extend(['--restart','unless-stopped','--env-file',str(path),'--label',f'org.cloudiff.deployment={deployment_id}','--label',f'org.cloudiff.environment={environment}','--label',f'org.cloudiff.project={slug}','--label',f'org.cloudiff.service={service}','--label',f'org.cloudiff.snapshot={snapshot_id}'])
            if spec.get('read_only'):command.append('--read-only')
            user=str(spec.get('user') or '')
            if user:command.extend(['--user',user])
            workdir=str(spec.get('working_dir') or '')
            if workdir:command.extend(['--workdir',workdir])
            for cap in spec.get('cap_add') or []:command.extend(['--cap-add',str(cap)])
            for cap in spec.get('cap_drop') or []:command.extend(['--cap-drop',str(cap)])
            for opt in spec.get('security_opt') or []:
                if str(opt):command.extend(['--security-opt',str(opt)])
            pids=spec.get('pids_limit')
            if pids not in (None,0,-1):command.extend(['--pids-limit',str(int(pids))])
            memory=int(spec.get('memory') or 0)
            if memory>0:command.extend(['--memory',str(memory)])
            nano=int(spec.get('nano_cpus') or 0)
            if nano>0:command.extend(['--cpus',str(nano/1_000_000_000)])
            shm=int(spec.get('shm_size') or 0)
            if shm>0:command.extend(['--shm-size',str(shm)])
            for tmp_path,tmp_value in (spec.get('tmpfs') or {}).items():command.extend(['--tmpfs',str(tmp_path)+((':'+str(tmp_value)) if tmp_value else '')])
            command.extend(_health_options(spec.get('healthcheck') or {}));command.extend(mount_args)
            entry=[str(x) for x in (spec.get('entrypoint') or [])];cmd=[str(x) for x in (spec.get('cmd') or [])]
            if entry:command.extend(['--entrypoint',entry[0]])
            command.append(snapshot_image_ref)
            if entry:command.extend(entry[1:])
            command.extend(cmd)
            try:cid=docker(*command,timeout=900).stdout.strip()
            finally:path.unlink(missing_ok=True)
            if spec.get('requires_egress'):docker('network','connect','--alias',service,egress,name,timeout=30)
            created.append(name);ports=[int(x) for x in (spec.get('ports') or []) if int(x)>0];port=int(snapshot['edge_port']) if service==snapshot['edge_service'] else (ports[0] if ports else 0);services.append({'service':service,'container_name':name,'container_id':cid,'image_id':snapshot_image_id,'source_image_id':str(spec.get('image_id') or ''),'snapshot_id':snapshot_id,'port':port,'healthcheck':'/','requires_egress':bool(spec.get('requires_egress')),'variable_names':sorted(env)})
        for name in created:docker('start',name,timeout=60)
        deadline=time.time()+900;pending=set(created);last={}
        while pending and time.time()<deadline:
            for name in list(pending):
                ready,status=_compose_container_ready(name);last[name]=status
                if ready:pending.remove(name)
            if pending:time.sleep(2)
        if pending:raise DeploymentError('compose_snapshot_health_failed','Um ou mais serviços do snapshot não ficaram saudáveis.',409,{'pending':sorted(pending),'status':last})
        routes=payload.get('routes') or [{'pathPrefix':'/','service':snapshot['edge_service'],'stripPrefix':False}]
        now=int(time.time());safe_services=[{k:v for k,v in item.items() if k!='container_id'} for item in services]
        connection=db();connection.execute('insert into deployments(deployment_id,project_slug,environment,build_job_id,plan_digest,build_plan_digest,config_revision,config_digest,toolchain_digest,archive_sha256,variables_digest,status,services_json,routes_json,error_json,created_at,updated_at,snapshot_id) values(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)',(deployment_id,slug,environment,snapshot_id,plan,snapshot['snapshot_digest'],config_revision,config_digest,toolchain_digest,snapshot['snapshot_digest'],variables_digest,'running',json.dumps(services,separators=(',',':')),json.dumps(routes,separators=(',',':')),'{}',now,now,snapshot_id));connection.commit();connection.close()
        runtime_configuration={'buildEnvironmentDigest':'','runtimeEnvironmentDigest':str(payload.get('runtime_environment_digest') or variables_digest),'environmentDigest':str(payload.get('environment_digest') or variables_digest),'buildJobId':snapshot_id}
        effective_variables={str(spec.get('service') or ''):_compose_effective_variables(variables,str(spec.get('service') or '')) for spec in (private.get('services') or []) if str(spec.get('service') or '')}
        _runtime_state_record({'project_slug':slug,'environment':environment,'deployment_id':deployment_id,'config_revision':config_revision,'config_digest':config_digest,'toolchain_digest':toolchain_digest,'build_job_id':snapshot_id,'variables':effective_variables},runtime_configuration,'running')
        return {'ok':True,'deployment_id':deployment_id,'project_slug':slug,'environment':environment,'source_kind':str(snapshot.get('source_kind') or 'linked-compose'),'snapshot_id':snapshot_id,'snapshot_digest':snapshot['snapshot_digest'],'artifact_image_id':'sha256:'+snapshot['snapshot_digest'],'source_commit':snapshot['source_commit'],'status':'running','services':safe_services,'routes':routes,'edge_service':snapshot['edge_service'],'edge_port':snapshot['edge_port'],'snapshotBacked':True,'sameSnapshotReusable':True,'secretValuesIncluded':False,'secretValuesPersistedRootOnly':True,'idempotent':False}
    except Exception as error:
        cleanup_resources(deployment_id);detail=error.as_dict() if isinstance(error,DeploymentError) else {'code':'compose_snapshot_deploy_failed','message':type(error).__name__}
        now=int(time.time());connection=db();connection.execute('insert or replace into deployments(deployment_id,project_slug,environment,build_job_id,plan_digest,build_plan_digest,config_revision,config_digest,toolchain_digest,archive_sha256,variables_digest,status,services_json,routes_json,error_json,created_at,updated_at,snapshot_id) values(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)',(deployment_id,slug,environment,snapshot_id,plan,str(snapshot.get('snapshot_digest') or '0'*64),config_revision,config_digest,toolchain_digest,str(snapshot.get('snapshot_digest') or '0'*64),variables_digest,'failed','[]',json.dumps(payload.get('routes') or [],separators=(',',':')),json.dumps(detail,separators=(',',':')),now,now,snapshot_id));connection.commit();connection.close();raise


def assigned_port(name:str,container_port:int)->int:
    data=json.loads(docker('inspect',name,timeout=30).stdout)[0]
    bindings=((data.get('NetworkSettings') or {}).get('Ports') or {}).get(f'{container_port}/tcp') or []
    for binding in bindings:
        if str(binding.get('HostIp') or '')=='127.0.0.1' and str(binding.get('HostPort') or '').isdigit():return int(binding['HostPort'])
    raise DeploymentError('deployment_port_unavailable','A porta local do deploy não foi atribuída.',502,{'container':name})


def probe(port:int,path:str,deadline:float)->dict:
    last='not_started'
    while time.time()<deadline:
        try:
            request=urllib.request.Request(f'http://127.0.0.1:{port}{path}',headers={'User-Agent':'CloudIFF-deployment-health'})
            with urllib.request.urlopen(request,timeout=3) as response:
                if response.status<500:return {'ok':True,'status':response.status,'path':path}
                last='http_'+str(response.status)
        except urllib.error.HTTPError as error:
            if error.code<500:return {'ok':True,'status':error.code,'path':path}
            last='http_'+str(error.code)
        except Exception as error:last=type(error).__name__
        time.sleep(1)
    return {'ok':False,'status':last,'path':path}


def cleanup_resources(deployment_id:str,dependency_containers:list[str]|None=None)->dict:
    prefix='cloudif-'+deployment_id.replace('_','-')+'-';names=docker('ps','-a','--format','{{.Names}}',check=False).stdout.splitlines();removed=[];network=network_name(deployment_id)
    bridges=docker('ps','-a','--filter','label=org.cloudiff.publication-bridge=true','--filter',f'label=org.cloudiff.deployment={deployment_id}','--format','{{.Names}}',check=False).stdout.splitlines()
    for bridge in bridges:docker('rm','-f',bridge,timeout=300,check=False);removed.append(bridge)
    for name in names:
        if name.startswith(prefix):docker('rm','-f',name,timeout=300,check=False);removed.append(name)
    detached=0
    for name in sorted(set(dependency_containers or [])):
        result=docker('network','disconnect','-f',network,name,timeout=30,check=False)
        if result.returncode==0:detached+=1
    egress_result=docker('network','rm',egress_network_name(deployment_id),timeout=30,check=False)
    network_result=docker('network','rm',network,timeout=30,check=False)
    volumes=docker('volume','ls','-q','--filter',f'label=org.cloudiff.deployment={deployment_id}',timeout=30,check=False).stdout.splitlines();volumes_removed=0
    for volume in volumes:
        if docker('volume','rm',volume,timeout=300,check=False).returncode==0:volumes_removed+=1
    shutil.rmtree(COMPOSE_RUNTIME_ROOT/deployment_id,ignore_errors=True)
    return {'containersRemoved':len(removed),'dependencyContainersDetached':detached,'volumesRemoved':volumes_removed,'networkRemoved':network_result.returncode==0,'egressNetworkRemoved':egress_result.returncode==0}


def env_file(deployment_id:str,service:str,variables:dict[str,str])->Path:
    RUN_DIR.mkdir(parents=True,exist_ok=True);os.chmod(RUN_DIR,0o700)
    fd,name=tempfile.mkstemp(prefix=deployment_id+'-'+service+'-',suffix='.env',dir=RUN_DIR,text=True)
    try:
        with os.fdopen(fd,'w',encoding='utf-8') as handle:
            for key,value in sorted(variables.items()):handle.write(f'{key}={value}\n')
            handle.flush();os.fsync(handle.fileno())
        os.chmod(name,0o600);return Path(name)
    except Exception:
        try:os.unlink(name)
        except FileNotFoundError:pass
        raise



def _runtime_scalar(value):
    if value is None:
        return ''
    if isinstance(value,bool):
        return 'true' if value else 'false'
    if isinstance(value,(str,int,float)):
        return str(value)
    raise ValueError('runtime_environment_value_not_scalar')


def _validated_runtime_configuration(payload):
    configuration=payload.get('runtimeConfiguration')
    legacy=configuration is None
    if legacy:
        public=payload.get('variables') or {}
        if not isinstance(public,dict):raise ValueError('invalid_runtime_configuration')
        digest=str(payload.get('variables_digest') or '')
        configuration={
            'project_slug':str(payload.get('project_slug') or ''),'environment':str(payload.get('environment') or ''),
            'job_id':str(payload.get('build_job_id') or ''),'publicRuntimeEnvironment':public,'secretRuntimeReferences':{},
            'runtimeEnvironmentDigest':digest,'environmentDigest':digest,'secretValuesIncluded':False,
        }
    if not isinstance(configuration,dict):raise ValueError('invalid_runtime_configuration')
    if configuration.get('secretValuesIncluded') is not False:raise ValueError('runtime_secret_contract_invalid')
    project=str(payload.get('project_slug') or payload.get('projectSlug') or '');environment=str(payload.get('environment') or '');build_job=str(payload.get('build_job_id') or '')
    if str(configuration.get('project_slug') or configuration.get('projectSlug') or '')!=project:raise ValueError('runtime_project_binding_mismatch')
    if str(configuration.get('environment') or '')!=environment:raise ValueError('runtime_environment_binding_mismatch')
    configuration_job=str(configuration.get('job_id') or configuration.get('buildJobId') or '')
    if configuration_job and configuration_job!=build_job:raise ValueError('runtime_build_binding_mismatch')
    public=configuration.get('publicRuntimeEnvironment') or {};secret=configuration.get('secretRuntimeReferences') or {}
    if not isinstance(public,dict) or not isinstance(secret,dict):raise ValueError('invalid_runtime_environment_contract')
    if any(bool(values) for values in secret.values() if isinstance(values,dict)):raise ValueError('secret_resolution_unavailable')
    normalized={}
    for service,values in public.items():
        if not isinstance(values,dict):raise ValueError('invalid_public_runtime_environment')
        normalized[str(service)]={}
        for name,value in values.items():
            if not re.fullmatch(r'[A-Z][A-Z0-9_]{0,127}',str(name)):raise ValueError('invalid_runtime_environment_name')
            normalized[str(service)][str(name)]=_runtime_scalar(value)
    runtime_digest=str(configuration.get('runtimeEnvironmentDigest') or '');environment_digest=str(configuration.get('environmentDigest') or '');build_environment_digest=str(configuration.get('buildEnvironmentDigest') or '')
    if not re.fullmatch(r'[a-f0-9]{64}',runtime_digest) or not re.fullmatch(r'[a-f0-9]{64}',environment_digest):raise ValueError('runtime_environment_digest_invalid')
    if build_environment_digest and not re.fullmatch(r'[a-f0-9]{64}',build_environment_digest):raise ValueError('build_environment_digest_invalid')
    return {'publicRuntimeEnvironment':normalized,'buildEnvironmentDigest':build_environment_digest,'runtimeEnvironmentDigest':runtime_digest,'environmentDigest':environment_digest,'buildJobId':configuration_job or build_job,'secretValuesIncluded':False,'legacyCompatibility':legacy}

def _apply_runtime_configuration(payload,configuration):
    public=configuration['publicRuntimeEnvironment']
    applications=payload.get('applications') or []
    application_names={str(item.get('service') or '') for item in applications if isinstance(item,dict)}
    services=payload.get('services') or []
    service_names=set()
    if services:
        if not isinstance(services,list):raise ValueError('invalid_deployment_services')
        for service in services:
            if not isinstance(service,dict):raise ValueError('invalid_deployment_service')
            name=str(service.get('name') or service.get('service') or '')
            if not name:raise ValueError('deployment_service_name_missing')
            service_names.add(name)
            existing=service.get('environment') or {}
            if not isinstance(existing,dict):raise ValueError('deployment_service_environment_must_be_object')
            merged={str(key):_runtime_scalar(value) for key,value in existing.items()};merged.update(public.get(name) or {});service['environment']=merged
            labels=service.get('labels') or {}
            if not isinstance(labels,dict):raise ValueError('deployment_service_labels_must_be_object')
            labels.update({'cloudiff.environment':str(payload.get('environment') or ''),'cloudiff.environment.digest':configuration['environmentDigest'],'cloudiff.runtime-environment.digest':configuration['runtimeEnvironmentDigest'],'cloudiff.build.job':configuration['buildJobId']});service['labels']=labels
    known=service_names or application_names
    unknown=sorted(set(public)-known)
    if unknown:raise ValueError('runtime_environment_unknown_service')
    variables=payload.get('variables') or {}
    if not isinstance(variables,dict):raise ValueError('invalid_variables')
    for name in known:
        existing=variables.get(name) or {}
        if not isinstance(existing,dict):raise ValueError('invalid_variables')
        merged={str(key):_runtime_scalar(value) for key,value in existing.items()};merged.update(public.get(name) or {});variables[name]=merged
    payload['variables']=variables
    payload['variables_digest']=hashlib.sha256(canonical(variables)).hexdigest()
    return payload

def _runtime_state_record(request:dict,runtime_configuration:dict,status:str='running')->None:
    variable_names={}
    for service,values in (request.get('variables') or {}).items():
        if isinstance(values,dict):variable_names[str(service)]=sorted(str(name) for name in values)
    record=(
        str(request.get('project_slug') or ''),str(request.get('environment') or ''),str(request.get('deployment_id') or ''),str(status or 'unknown'),
        int(request.get('config_revision') or 0),str(request.get('config_digest') or ''),str(request.get('toolchain_digest') or ''),
        str(runtime_configuration.get('buildEnvironmentDigest') or ''),str(runtime_configuration.get('runtimeEnvironmentDigest') or ''),str(runtime_configuration.get('environmentDigest') or ''),
        str(request.get('build_job_id') or ''),json.dumps(variable_names,ensure_ascii=False,sort_keys=True,separators=(',',':')),int(time.time()),
    )
    connection=db();connection.execute('''insert into runtime_states(project_slug,environment,deployment_id,status,config_revision,config_digest,toolchain_digest,build_environment_digest,runtime_environment_digest,environment_digest,build_job_id,variable_names_json,updated_at) values(?,?,?,?,?,?,?,?,?,?,?,?,?) on conflict(project_slug,environment) do update set deployment_id=excluded.deployment_id,status=excluded.status,config_revision=excluded.config_revision,config_digest=excluded.config_digest,toolchain_digest=excluded.toolchain_digest,build_environment_digest=excluded.build_environment_digest,runtime_environment_digest=excluded.runtime_environment_digest,environment_digest=excluded.environment_digest,build_job_id=excluded.build_job_id,variable_names_json=excluded.variable_names_json,updated_at=excluded.updated_at''',record);connection.commit();connection.close()

def project_runtime_state(project_slug:str,environment:str)->dict:
    if not SLUG_RE.fullmatch(str(project_slug or '')):raise DeploymentError('invalid_project_slug','project_slug é inválido.',400)
    if environment not in ENVIRONMENTS:raise DeploymentError('invalid_environment','environment deve ser homologation ou production.',400)
    connection=db();row=connection.execute('select * from runtime_states where project_slug=? and environment=?',(project_slug,environment)).fetchone()
    if row:
        deployment=connection.execute('select status from deployments where deployment_id=?',(row['deployment_id'],)).fetchone()
    else:deployment=None
    connection.close()
    if not row:return {'ok':True,'projectSlug':project_slug,'environment':environment,'states':[],'count':0,'secretValuesIncluded':False,'secretReferencesIncluded':False,'effectsExecuted':False}
    status=str((deployment['status'] if deployment else row['status']) or row['status'])
    state={'deploymentId':row['deployment_id'],'status':status,'configRevision':int(row['config_revision']),'configDigest':row['config_digest'],'toolchainDigest':row['toolchain_digest'],'buildEnvironmentDigest':row['build_environment_digest'],'runtimeEnvironmentDigest':row['runtime_environment_digest'],'environmentDigest':row['environment_digest'],'buildJobId':row['build_job_id'],'variableNames':json.loads(row['variable_names_json'] or '{}'),'updatedAt':int(row['updated_at'])}
    return {'ok':True,'projectSlug':project_slug,'environment':environment,'states':[state],'count':1,'secretValuesIncluded':False,'secretReferencesIncluded':False,'effectsExecuted':False}

def _runtime_state_authorized(headers)->bool:
    presented=str(headers.get('Authorization') or '');expected='Bearer '+TOKEN
    return bool(TOKEN) and hmac.compare_digest(presented,expected)


def create_deployment(payload:Any)->dict:
    runtime_configuration=_validated_runtime_configuration(payload)
    _apply_runtime_configuration(payload,runtime_configuration)
    request=normalize_payload(payload);deployment_id=request['deployment_id'];now=int(time.time())
    conn=db();row=conn.execute('select * from deployments where deployment_id=?',(deployment_id,)).fetchone();conn.close()
    if row:
        if row['plan_digest']==request['deployment_plan_digest'] and row['variables_digest']==request['variables_digest'] and row['status']=='running':
            result=status_deployment(deployment_id);result['idempotent']=True;return result
        raise DeploymentError('deployment_id_conflict','deployment_id já foi usado por outro plano.',409)
    validations={app['service']:validate_image_labels(request,app) for app in request['applications']}
    network=network_name(deployment_id);docker('network','create','--label',f'org.cloudiff.deployment={deployment_id}','--label',f'org.cloudiff.environment={request["environment"]}',network,timeout=30)
    services=[];safe_dependencies=[]
    try:
        for dependency in request['dependencies']:
            safe,bindings=ensure_mongodb_dependency(request,network,dependency);safe_dependencies.append(safe);target=dependency['service']
            collisions=sorted(set(request['variables'][target])&set(bindings))
            if collisions:raise DeploymentError('dependency_variable_collision','Bindings gerados colidem com variáveis do serviço.',409,{'name':dependency['name'],'variables':collisions})
            request['variables'][target].update(bindings)
        for app in request['applications']:
            service=app['service'];name=container_name(deployment_id,service)
            generated={'CLOUDIF_PROJECT_SLUG':request['project_slug'],'CLOUDIF_ENVIRONMENT':request['environment'],'CLOUDIF_CONFIG_REVISION':str(request['config_revision']),'CLOUDIF_BUILD_JOB_ID':request['build_job_id'],'CLOUDIF_DEPLOYMENT_ID':deployment_id,'CLOUDIF_SERVICE':service}
            variables={**request['variables'].get(service,{}),**generated};path=env_file(deployment_id,service,variables)
            try:
                command=['run','-d','--name',name,'--network',network,'--network-alias',service,'--restart','unless-stopped','--read-only','--tmpfs','/tmp:rw,noexec,nosuid,size=64m','--cap-drop','ALL','--security-opt','no-new-privileges','--pids-limit','256','--memory','512m','--cpus','1.0','-p',f'127.0.0.1::{app["port"]}','--env-file',str(path),'--label',f'org.cloudiff.deployment={deployment_id}','--label',f'org.cloudiff.environment={request["environment"]}','--label',f'org.cloudiff.project={request["project_slug"]}','--label',f'org.cloudiff.service={service}',app['image_id']]
                container_id=docker(*command,timeout=120).stdout.strip()
            finally:path.unlink(missing_ok=True)
            dependency_containers=[item['container_name'] for item in safe_dependencies if item['service']==service]
            services.append({**app,'container_name':name,'container_id':container_id,'host_port':assigned_port(name,app['port']),'image_validation':validations[service],'variable_names':sorted(variables),'dependency_containers':dependency_containers})
        health={item['service']:probe(item['host_port'],item['healthcheck'],time.time()+90) for item in services};failed={name:value for name,value in health.items() if not value.get('ok')}
        if failed:raise DeploymentError('deployment_healthcheck_failed','Um ou mais serviços não ficaram prontos.',409,failed)
        safe_services=[{key:value for key,value in item.items() if key not in {'host_port','image_validation'}} for item in services]
        conn=db();conn.execute('insert into deployments(deployment_id,project_slug,environment,build_job_id,plan_digest,build_plan_digest,config_revision,config_digest,toolchain_digest,archive_sha256,variables_digest,status,services_json,routes_json,error_json,created_at,updated_at) values(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)',(deployment_id,request['project_slug'],request['environment'],request['build_job_id'],request['deployment_plan_digest'],request['build_plan_digest'],request['config_revision'],request['config_digest'],request['toolchain_digest'],request['archive_sha256'],request['variables_digest'],'running',json.dumps(services,separators=(',',':')),json.dumps(request['routes'],separators=(',',':')),'{}',now,now));conn.commit();conn.close()
        _runtime_state_record(request,runtime_configuration,'running')
        safe_dependencies_out=[{key:value for key,value in item.items() if key not in {'container_id','created_container','created_volume'}} for item in safe_dependencies]
        return {'ok':True,'deployment_id':deployment_id,'project_slug':request['project_slug'],'environment':request['environment'],'build_job_id':request['build_job_id'],'status':'running','services':safe_services,'dependencies':safe_dependencies_out,'routes':request['routes'],'health':health,'created_at':now,'network_internal':False,'ports_loopback_only':True,'dependency_ports_published':False,'persistent_dependencies':bool(safe_dependencies),'read_only':True,'capabilities_dropped':True,'variables_digest':request['variables_digest'],'variable_values_returned':False,'secrets_persisted':False,'idempotent':False}
    except Exception as error:
        cleanup_resources(deployment_id,[item['container_name'] for item in safe_dependencies]);detail=error.as_dict() if isinstance(error,DeploymentError) else {'code':'deployment_create_failed','message':type(error).__name__}
        conn=db();conn.execute('insert or replace into deployments(deployment_id,project_slug,environment,build_job_id,plan_digest,build_plan_digest,config_revision,config_digest,toolchain_digest,archive_sha256,variables_digest,status,services_json,routes_json,error_json,created_at,updated_at) values(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)',(deployment_id,request['project_slug'],request['environment'],request['build_job_id'],request['deployment_plan_digest'],request['build_plan_digest'],request['config_revision'],request['config_digest'],request['toolchain_digest'],request['archive_sha256'],request['variables_digest'],'failed','[]',json.dumps(request['routes'],separators=(',',':')),json.dumps(detail,separators=(',',':')),now,now));conn.commit();conn.close();raise


def row_to_status(row:sqlite3.Row)->dict:
    services=json.loads(row['services_json'] or '[]');safe=[]
    for item in services:
        safe.append({key:value for key,value in item.items() if key not in {'host_port','image_validation'}})
    result={'ok':True,'deployment_id':row['deployment_id'],'project_slug':row['project_slug'],'environment':row['environment'],'build_job_id':row['build_job_id'],'plan_digest':row['plan_digest'],'build_plan_digest':row['build_plan_digest'],'config_revision':row['config_revision'],'config_digest':row['config_digest'],'toolchain_digest':row['toolchain_digest'],'archive_sha256':row['archive_sha256'],'variables_digest':row['variables_digest'],'status':row['status'],'services':safe,'routes':json.loads(row['routes_json'] or '[]'),'error':json.loads(row['error_json'] or '{}'),'created_at':row['created_at'],'updated_at':row['updated_at'],'ports_loopback_only':True,'dependency_ports_published':False,'persistent_dependencies':any(bool(item.get('dependency_containers')) for item in services),'variable_values_returned':False,'secrets_persisted':False}
    if 'snapshot_id' in row.keys() and str(row['snapshot_id'] or ''):
        result.update({'source_kind':'linked-compose','snapshot_id':str(row['snapshot_id']),'snapshotBacked':True,'secretValuesPersistedRootOnly':True});result['secrets_persisted']=True
    return result


def status_deployment(deployment_id:str)->dict:
    if not DEPLOYMENT_RE.fullmatch(deployment_id):raise DeploymentError('invalid_deployment_id','deployment_id é inválido.',400)
    conn=db();row=conn.execute('select * from deployments where deployment_id=?',(deployment_id,)).fetchone();conn.close()
    if not row:raise DeploymentError('deployment_not_found','Deploy não encontrado.',404)
    result=row_to_status(row)
    if row['status']=='running':
        persisted=json.loads(row['services_json'] or '[]');names={item['container_name'] for item in persisted};names.update(name for item in persisted for name in (item.get('dependency_containers') or []));active=set(docker('ps','--format','{{.Names}}',check=False).stdout.splitlines())
        if not names<=active:
            conn=db();conn.execute("update deployments set status='failed',error_json=?,updated_at=? where deployment_id=?",(json.dumps({'code':'deployment_container_missing','message':'Um container não está em execução.'},separators=(',',':')),int(time.time()),deployment_id));conn.commit();conn.close();result['status']='failed'
    return result


def remove_deployment(deployment_id:str,reason:str='removed')->dict:
    if not DEPLOYMENT_RE.fullmatch(str(deployment_id or '')):raise DeploymentError('invalid_deployment_id','deployment_id inválido.',400)
    connection=db();row=connection.execute('select * from deployments where deployment_id=?',(deployment_id,)).fetchone();connection.close()
    if not row:return {'ok':True,'deployment_id':deployment_id,'status':reason,'removed':True,'idempotent':True,'removed_at':int(time.time())}
    persisted=json.loads((row['services_json'] or '') or '[]');dependencies=[name for item in persisted for name in (item.get('dependency_containers') or [])+(item.get('external_dependency_containers') or [])];cleanup=cleanup_resources(deployment_id,dependencies);now=int(time.time())
    conn=db();conn.execute('begin immediate');conn.execute('delete from runtime_states where deployment_id=?',(deployment_id,));conn.execute('delete from deployments where deployment_id=?',(deployment_id,));conn.commit();conn.close()
    return {'ok':True,'deployment_id':deployment_id,'status':reason,'removed':True,'idempotent':False,**cleanup,'removed_at':now}


def _recover_completed_preview_snapshot(connection:sqlite3.Connection,row:sqlite3.Row)->bool:
    snapshot_id=str(row['snapshot_id'] or '');root=COMPOSE_SNAPSHOT_ROOT/snapshot_id
    manifest_path=root/'manifest.json';private_path=root/'private-spec.json'
    if not root.is_dir() or not manifest_path.is_file() or not private_path.is_file():return False
    try:manifest=json.loads(manifest_path.read_text())
    except Exception:return False
    if str(manifest.get('source_kind') or '')!='preview-runtime' or str(manifest.get('project_slug') or '')!=str(row['project_slug'] or ''):return False
    private_sha=str(manifest.get('private_spec_sha256') or '')
    if not re.fullmatch(r'[a-f0-9]{64}',private_sha) or _sha_file(private_path)!=private_sha:return False
    total=0
    for service in manifest.get('services') or []:
        name=str(service.get('service') or '')
        if not re.fullmatch(r'[A-Za-z0-9_.-]+',name):return False
        rootfs=service.get('rootfs') or {};rootfs_path=root/'artifacts'/name/'rootfs.tar'
        if not rootfs_path.is_file() or int(rootfs.get('bytes') or -1)!=rootfs_path.stat().st_size or _sha_file(rootfs_path)!=str(rootfs.get('sha256') or ''):return False
        total+=rootfs_path.stat().st_size
        for mount in service.get('mounts') or []:
            filename=str(mount.get('file') or '')
            if not re.fullmatch(r'mount-[0-9]+\.tar',filename):return False
            archive=root/'artifacts'/name/filename
            if not archive.is_file() or int(mount.get('bytes') or -1)!=archive.stat().st_size or _sha_file(archive)!=str(mount.get('sha256') or ''):return False
            total+=archive.stat().st_size
    if total!=int(manifest.get('artifact_bytes') or -1):return False
    snapshot_digest=hashlib.sha256(canonical(manifest)).hexdigest()
    connection.execute('update compose_snapshots set source_digest=?,snapshot_digest=?,source_commit=?,edge_service=?,edge_port=?,manifest_json=?,status=? where snapshot_id=?',(
      str(manifest.get('source_digest') or row['source_digest'] or ''),snapshot_digest,str(manifest.get('source_commit') or row['source_commit'] or ''),str(manifest.get('edge_service') or row['edge_service'] or 'app'),int(manifest.get('edge_port') or row['edge_port'] or 0),json.dumps(manifest,ensure_ascii=False,separators=(',',':')),'ready',snapshot_id))
    return True


def recover_interrupted_preview_snapshots()->dict:
    connection=db();rows=connection.execute("select * from compose_snapshots where status='capturing'").fetchall();projects={str(row['project_slug'] or '') for row in rows if str(row['project_slug'] or '')};completed=[];failed=[]
    for row in rows:
        snapshot_id=str(row['snapshot_id'] or '')
        try:done=_recover_completed_preview_snapshot(connection,row)
        except Exception:done=False
        if done:
            completed.append(snapshot_id)
            for tmp in COMPOSE_SNAPSHOT_ROOT.glob('.'+snapshot_id+'.tmp-*'):shutil.rmtree(tmp,ignore_errors=True)
            continue
        try:manifest=json.loads(row['manifest_json'] or '{}')
        except Exception:manifest={}
        manifest.update({'source_kind':str(manifest.get('source_kind') or 'preview-runtime'),'services':[],'captureStatus':'failed','captureErrorCode':'executor_restarted_during_capture'})
        connection.execute('update compose_snapshots set manifest_json=?,status=? where snapshot_id=?',(json.dumps(manifest,ensure_ascii=False,separators=(',',':')),'failed',snapshot_id));failed.append(snapshot_id)
        for tmp in COMPOSE_SNAPSHOT_ROOT.glob('.'+snapshot_id+'.tmp-*'):shutil.rmtree(tmp,ignore_errors=True)
    connection.commit();connection.close();recovered=[]
    if projects:
        listed=docker('ps','-aq','--filter','status=paused',timeout=30,check=False)
        for cid in (listed.stdout or '').splitlines():
            inspect=_json_rows(docker('inspect',cid.strip(),timeout=30,check=False))
            if not inspect:continue
            item=inspect[0];labels=(item.get('Config') or {}).get('Labels') or {};project=str(labels.get('org.cloudiff.project') or labels.get('com.cloudiff.project') or labels.get('cloudif.project') or '');stage=str(labels.get('org.cloudiff.stage') or labels.get('com.cloudiff.environment') or labels.get('cloudif.stage') or '')
            if project in projects and stage in {'preview','restored-candidate'}:
                name=str(item.get('Name') or '').lstrip('/');docker('unpause',name,timeout=30,check=False);recovered.append(name)
    return {'completedCaptures':sorted(completed),'failedCaptures':len(failed),'failedSnapshotIds':sorted(failed),'unpaused':sorted(recovered)}


class Handler(BaseHTTPRequestHandler):
    server_version='CloudIFFMultiserviceDeploymentExecutor/1'
    def log_message(self,*args):pass
    def authorized(self):return _runtime_state_authorized(self.headers)
    def out(self,status:int,data:dict):
        raw=json.dumps(data,ensure_ascii=False,separators=(',',':')).encode()
        try:self.send_response(status);self.send_header('Content-Type','application/json');self.send_header('Cache-Control','no-store');self.send_header('X-Content-Type-Options','nosniff');self.send_header('Content-Length',str(len(raw)));self.end_headers();self.wfile.write(raw)
        except (BrokenPipeError,ConnectionResetError):return None
    def body(self):
        size=int(self.headers.get('Content-Length','0') or '0')
        if size<2 or size>MAX_BODY:raise DeploymentError('invalid_length','Corpo inválido.',400)
        data=json.loads(self.rfile.read(size));return data
    def error(self,error):
        if isinstance(error,DeploymentError):return self.out(error.status,{'ok':False,'error':error.as_dict()})
        return self.out(500,{'ok':False,'error':{'code':'deployment_executor_failed','message':'O executor falhou.'}})
    def do_GET(self):
        if self.path=='/health':
            conn=db();counts={row['status']:row['n'] for row in conn.execute('select status,count(*) n from deployments group by status')};conn.close();return self.out(200,{'ok':True,'service':'cloudif-multiservice-deployment-executor','deployments':counts,'portsLoopbackOnly':True,'persistent':True,'variableValuesReturned':False})
        if not self.authorized():return self.out(401,{'ok':False,'error':{'code':'unauthorized','message':'Credencial interna inválida.'}})
        parsed=urllib.parse.urlparse(self.path);runtime_match=re.fullmatch(r'/v1/projects/([a-z0-9][a-z0-9-]{0,62})/runtime-state',parsed.path)
        if runtime_match:
            environment=(urllib.parse.parse_qs(parsed.query).get('environment') or [''])[0]
            try:return self.out(200,project_runtime_state(runtime_match.group(1),environment))
            except Exception as error:return self.error(error)
        source_match=re.fullmatch(r'/v1/compose-sources/([a-z0-9][a-z0-9-]{0,62})',parsed.path)
        if source_match:
            try:return self.out(200,compose_source_state(source_match.group(1)))
            except Exception as error:return self.error(error)
        snapshot_match=re.fullmatch(r'/v1/compose-snapshots/(snap_[a-f0-9]{24})',parsed.path)
        if snapshot_match:
            try:return self.out(200,compose_snapshot_status(snapshot_match.group(1)))
            except Exception as error:return self.error(error)
        match=re.fullmatch(r'/v1/deployments/(dep_[a-f0-9]{24})',parsed.path)
        if match:
            try:return self.out(200,status_deployment(match.group(1)))
            except Exception as error:return self.error(error)
        return self.out(404,{'ok':False,'error':{'code':'not_found','message':'Rota não encontrada.'}})
    def do_POST(self):
        if not self.authorized():return self.out(401,{'ok':False,'error':{'code':'unauthorized','message':'Credencial interna inválida.'}})
        try:
            if self.path=='/v1/deployments':return self.out(201,create_deployment(self.body()))
            if self.path=='/v1/preview-runtime-snapshots':return self.out(201,create_preview_runtime_snapshot(self.body()))
            if self.path=='/v1/compose-snapshots/deploy':return self.out(201,deploy_compose_snapshot(self.body()))
            if self.path=='/v1/compose-snapshots/rehydrate-historical':return self.out(200,rehydrate_historical_deployment(self.body()))
            if self.path=='/v1/compose-snapshots/rehydrate-application-current-database':return self.out(200,rehydrate_historical_application(self.body()))
            if self.path=='/v1/compose-deployments/reconfigure':return self.out(200,reconfigure_compose_deployment(self.body()))
            if self.path=='/v1/compose-deployments/promote':return self.out(200,promote_compose_deployment(self.body()))
            if self.path=='/v1/deployments/deactivate':return self.out(200,deactivate_deployment(self.body()))
            if self.path=='/v1/deployments/reactivate':return self.out(200,reactivate_deployment(self.body()))
            if self.path=='/v1/compose-source-preview-bridge':return self.out(201,ensure_source_preview_bridge(self.body()))
            if self.path=='/v1/publication-bridges':return self.out(201,ensure_publication_bridge(self.body()))
            if self.path=='/v1/publication-bridges/activate':return self.out(200,activate_publication_bridge(self.body()))
            if self.path=='/v1/publication-bridges/deactivate':return self.out(200,deactivate_publication_bridges(self.body()))
            return self.out(404,{'ok':False,'error':{'code':'not_found','message':'Rota não encontrada.'}})
        except Exception as error:return self.error(error)
    def do_DELETE(self):
        if not self.authorized():return self.out(401,{'ok':False,'error':{'code':'unauthorized','message':'Credencial interna inválida.'}})
        match=re.fullmatch(r'/v1/deployments/(dep_[a-f0-9]{24})',self.path)
        if match:
            try:return self.out(200,remove_deployment(match.group(1)))
            except Exception as error:return self.error(error)
        snapshot_match=re.fullmatch(r'/v1/compose-snapshots/(snap_[a-f0-9]{24})',self.path)
        if snapshot_match:
            try:return self.out(200,remove_compose_snapshot(snapshot_match.group(1)))
            except Exception as error:return self.error(error)
        return self.out(404,{'ok':False,'error':{'code':'not_found','message':'Rota não encontrada.'}})


if __name__=='__main__':
    if not TOKEN:raise SystemExit('missing token')
    init_db();recover_interrupted_preview_snapshots();recover_interrupted_compose_reconfigurations();ThreadingHTTPServer((HOST,PORT),Handler).serve_forever()
