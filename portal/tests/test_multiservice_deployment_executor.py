from __future__ import annotations

import hashlib
import importlib.util
import json
import os
import subprocess
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

ROOT=Path(__file__).resolve().parents[2]
SOURCE=ROOT/'components/runtime/current-apps/multiservice-deployment-executor-current/cloudif-multiservice-deployment-executor.py'
UNIT=ROOT/'components/runtime/etc/systemd/system/cloudif-multiservice-deployment-executor.service'


def load_module():
    spec=importlib.util.spec_from_file_location('multiservice_deployment_executor_test',SOURCE)
    module=importlib.util.module_from_spec(spec);assert spec.loader;spec.loader.exec_module(module);return module


class MultiserviceDeploymentExecutorTests(unittest.TestCase):
    def setUp(self):
        self.temp=tempfile.TemporaryDirectory();root=Path(self.temp.name)
        self.module=load_module();self.module.DB_PATH=root/'deployments.db';self.module.RUN_DIR=root/'run';self.module.init_db()

    def tearDown(self):self.temp.cleanup()

    def payload(self):
        variables={'web':{'PUBLIC_MODE':'school'},'api':{'DATABASE_URL':'postgres://internal'}}
        return {
            'deployment_id':'dep_'+'a'*24,'project_slug':'demo','environment':'homologation',
            'build_job_id':'build_'+'b'*24,'deployment_plan_digest':'d'*64,
            'build_plan_digest':'e'*64,'config_revision':2,'config_digest':'c'*64,
            'toolchain_digest':'a'*64,'archive_sha256':'f'*64,
            'applications':[
                {'service':'web','image_id':'sha256:'+'1'*64,'application_digest':'2'*64,'port':8080,'healthcheck':'/__cloudif_health'},
                {'service':'api','image_id':'sha256:'+'3'*64,'application_digest':'4'*64,'port':3000,'healthcheck':'/health'},
            ],
            'routes':[{'pathPrefix':'/api','service':'api','stripPrefix':False},{'pathPrefix':'/','service':'web','stripPrefix':False}],
            'variables':variables,
            'variables_digest':hashlib.sha256(self.module.canonical(variables)).hexdigest(),
        }

    def image(self,service,digest,image_id):
        return {'Id':image_id,'Config':{'User':'65532:65532','Labels':{
            'org.cloudiff.kind':'application','org.cloudiff.project':'demo','org.cloudiff.service':service,
            'org.cloudiff.config-revision':'2','org.cloudiff.config-digest':'c'*64,
            'org.cloudiff.toolchain-digest':'a'*64,'org.cloudiff.archive-sha256':'f'*64,'org.cloudiff.application-digest':digest,
        }}}

    def test_bridge_refuses_unowned_or_generic_service_backend(self):
        status={'services':[{'service':'api','port':3000,'container_name':'api'}],
                'routes':[{'pathPrefix':'/','service':'api'}]}
        with self.assertRaises(self.module.DeploymentError):
            self.module._publication_bridge_config(status)
        status['services'][0]['container_name']='cloudif-dep-'+'b'*24+'-api'
        with self.assertRaises(self.module.DeploymentError):
            self.module._publication_bridge_config(status,expected_project='agenda-unica',expected_deployment='dep_'+'a'*24)

    def test_bridge_routes_only_to_project_deployment_container(self):
        name='cloudif-dep-'+'a'*24+'-api'
        status={'services':[{'service':'api','port':3000,'container_name':name}],
                'routes':[{'pathPrefix':'/','service':'api'}]}
        config=self.module._publication_bridge_config(status,expected_project='agenda-unica',expected_deployment='dep_'+'a'*24)
        self.assertIn(name+':3000',config)
        self.assertNotIn('http://api:3000',config)

    def test_bridge_reconcile_rewrites_config_in_place_and_reloads(self):
        nl=chr(10)
        with tempfile.TemporaryDirectory() as t:
            cfg=Path(t)/'nginx.conf';cfg.write_text('old-config'+nl);ino=cfg.stat().st_ino
            calls=[]
            def fake_docker(*args,timeout=90,check=True):
                calls.append(args);return subprocess.CompletedProcess(args,0,'','')
            with patch.object(self.module,'docker',side_effect=fake_docker):
                changed=self.module._reconcile_existing_bridge_config('bridge-name',cfg,'new-config'+nl,True)
            self.assertTrue(changed);self.assertEqual(cfg.read_text(),'new-config'+nl)
            self.assertEqual(cfg.stat().st_ino,ino)
            self.assertIn(('exec','bridge-name','nginx','-t'),[c[:4] for c in calls])
            self.assertIn(('exec','bridge-name','nginx','-s','reload'),[c[:5] for c in calls])

    def test_bridge_reconcile_rolls_back_on_reload_failure(self):
        nl=chr(10)
        with tempfile.TemporaryDirectory() as t:
            cfg=Path(t)/'nginx.conf';cfg.write_text('old-config'+nl)
            def fake_docker(*args,timeout=90,check=True):
                if args[:3]==('exec','bridge-name','nginx') and '-t' in args:raise self.module.DeploymentError('nginx_test_failed','x',502)
                return subprocess.CompletedProcess(args,0,'','')
            with patch.object(self.module,'docker',side_effect=fake_docker):
                with self.assertRaises(self.module.DeploymentError):self.module._reconcile_existing_bridge_config('bridge-name',cfg,'bad-config'+nl,True)
            self.assertEqual(cfg.read_text(),'old-config'+nl)

    def test_bridge_reconcile_offline_or_identical_is_safe(self):
        nl=chr(10)
        with tempfile.TemporaryDirectory() as t:
            cfg=Path(t)/'nginx.conf';cfg.write_text('same'+nl)
            with patch.object(self.module,'docker') as d:
                self.assertFalse(self.module._reconcile_existing_bridge_config('b',cfg,'same'+nl,True))
                d.assert_not_called()
            with self.assertRaises(self.module.DeploymentError):
                self.module._reconcile_existing_bridge_config('b',cfg,'other'+nl,False)
            self.assertEqual(cfg.read_text(),'same'+nl)

    def test_preview_bridge_mount_accepts_only_owned_readonly_file(self):
        with tempfile.TemporaryDirectory() as t:
            root=Path(t)/'bridge';root.mkdir();cfg=root/'nginx.conf';cfg.write_text('x')
            good={'Mounts':[{'Destination':'/etc/nginx/nginx.conf','Source':str(cfg),'Type':'bind','RW':False}]}
            self.assertEqual(self.module._preview_bridge_config_mount(good,root),cfg)
            for mutate in ('rw','external','symlink','dup'):
                row={'Mounts':[{'Destination':'/etc/nginx/nginx.conf','Source':str(cfg),'Type':'bind','RW':False}]}
                if mutate=='rw':row['Mounts'][0]['RW']=True
                if mutate=='external':
                    other=Path(t)/'out';other.mkdir();f=other/'nginx.conf';f.write_text('y');row['Mounts'][0]['Source']=str(f)
                if mutate=='symlink':
                    link=root/'link.conf';link.symlink_to(cfg);row['Mounts'][0]['Source']=str(link)
                if mutate=='dup':row['Mounts'].append(dict(row['Mounts'][0]))
                with self.subTest(mutate=mutate):
                    with self.assertRaises(self.module.DeploymentError):self.module._preview_bridge_config_mount(row,root)

    def test_idempotent_preview_bridge_reconciles_mounted_config(self):
        with tempfile.TemporaryDirectory() as t:
            root=Path(t)/'cloudif-p1020-w3-preview-web';root.mkdir()
            cfg=root/'nginx.conf';cfg.write_text('drifted')
            name='cloudif-p1020-w3-preview-web'
            labels={'org.cloudiff.source-preview-bridge':'true','org.cloudiff.project':'agenda-unica','org.cloudiff.public-number':'1020','org.cloudiff.stage':'preview','org.cloudiff.stage-number':'3','org.cloudiff.source-digest':'d'*64}
            row={'Id':'a'*64,'Config':{'Labels':labels},'State':{'Running':True},'Mounts':[{'Destination':'/etc/nginx/nginx.conf','Source':str(cfg),'Type':'bind','RW':False}],'NetworkSettings':{'Networks':{'priv':{}}}}
            edge={'Name':'/agenda-api-1','Config':{'Labels':{'com.docker.compose.service':'api'}},'NetworkSettings':{'Networks':{'priv':{}}}}
            calls={'reconcile':[]}
            def fake_reconcile(n,c,desired,running):calls['reconcile'].append((n,str(c),running));return True
            with patch.multiple(self.module,
                compose_source_state=lambda slug:{'edge_service':'api','edge_port':8080,'source_digest':'d'*64},
                _compose_source_rows=lambda slug:('proj','','',[edge]),
                inspect_image=lambda ref:{'Id':self.module.PUBLICATION_BRIDGE_IMAGE_ID},
                _reconcile_existing_bridge_config=fake_reconcile,
                PUBLICATION_BRIDGE_ROOT=Path(t)):
                with patch.object(self.module,'docker',return_value=subprocess.CompletedProcess([],0,json.dumps([row]),'')):
                    out=self.module.ensure_source_preview_bridge({'project_slug':'agenda-unica','public_number':1020,'generation':3})
            self.assertTrue(out['idempotent'])
            self.assertEqual(calls['reconcile'],[(name,str(cfg),True)])

    def test_executor_sqlite_uses_wal_and_long_busy_timeout(self):
        con=self.module.db()
        self.assertEqual(con.execute('pragma journal_mode').fetchone()[0].lower(),'wal')
        self.assertGreaterEqual(int(con.execute('pragma busy_timeout').fetchone()[0]),60000)
        self.assertEqual(int(con.execute('pragma synchronous').fetchone()[0]),1)
        con.close()

    def test_normalization_binds_variable_values_by_digest(self):
        normalized=self.module.normalize_payload(self.payload())
        self.assertEqual(normalized['variables']['api']['DATABASE_URL'],'postgres://internal')
        changed=self.payload();changed['variables']['api']['DATABASE_URL']='changed'
        with self.assertRaisesRegex(self.module.DeploymentError,'variables_digest_mismatch'):
            self.module.normalize_payload(changed)

    def test_newline_and_invalid_variable_name_are_rejected(self):
        for name,value in [('BAD-NAME','x'),('GOOD_NAME','a\nb')]:
            payload=self.payload();payload['variables']['api']={name:value};payload['variables_digest']=hashlib.sha256(self.module.canonical(payload['variables'])).hexdigest()
            with self.subTest(name=name):
                with self.assertRaises(self.module.DeploymentError):self.module.normalize_payload(payload)

    def test_create_uses_hardened_containers_and_does_not_persist_values(self):
        calls=[]
        images={
            'sha256:'+'1'*64:self.image('web','2'*64,'sha256:'+'1'*64),
            'sha256:'+'3'*64:self.image('api','4'*64,'sha256:'+'3'*64),
        }
        ports={'web':41001,'api':41002}
        def fake_docker(*args,timeout=90,check=True):
            calls.append(args)
            if args[:2]==('image','inspect'):
                return subprocess.CompletedProcess(args,0,json.dumps([images[args[2]]]),'')
            if args and args[0]=='run':
                service='web' if args[-1]=='sha256:'+'1'*64 else 'api'
                return subprocess.CompletedProcess(args,0,'container-'+service+'\n','')
            if args and args[0]=='inspect':
                service='web' if args[1].endswith('-web') else 'api';port=8080 if service=='web' else 3000
                data=[{'NetworkSettings':{'Ports':{f'{port}/tcp':[{'HostIp':'127.0.0.1','HostPort':str(ports[service])}]}}}]
                return subprocess.CompletedProcess(args,0,json.dumps(data),'')
            return subprocess.CompletedProcess(args,0,'','')
        with patch.object(self.module,'docker',side_effect=fake_docker),patch.object(self.module,'probe',return_value={'ok':True,'status':200}):
            result=self.module.create_deployment(self.payload())
        self.assertTrue(result['ok']);self.assertEqual(result['status'],'running')
        self.assertFalse(result['variable_values_returned']);self.assertFalse(result['secrets_persisted'])
        rendered=json.dumps(result)
        self.assertNotIn('postgres://internal',rendered);self.assertNotIn('school',rendered)
        run_calls=[list(call) for call in calls if call and call[0]=='run']
        self.assertEqual(len(run_calls),2)
        for command in run_calls:
            for marker in ('--read-only','--cap-drop','ALL','--security-opt','no-new-privileges','--restart','unless-stopped','--env-file'):
                self.assertIn(marker,command)
            self.assertTrue(any(str(x).startswith('127.0.0.1::') for x in command))
        con=self.module.db();row=con.execute('select services_json,error_json from deployments').fetchone();con.close()
        persisted=' '.join(row)
        self.assertNotIn('postgres://internal',persisted);self.assertNotIn('school',persisted)
        self.assertEqual(list(self.module.RUN_DIR.glob('*.env')),[])

    def test_image_toolchain_digest_mismatch_is_blocked(self):
        payload=self.module.normalize_payload(self.payload())
        image=self.image('web','2'*64,'sha256:'+'1'*64)
        image['Config']['Labels']['org.cloudiff.toolchain-digest']='9'*64
        with patch.object(self.module,'inspect_image',return_value=image):
            with self.assertRaisesRegex(self.module.DeploymentError,'image_label_mismatch'):
                self.module.validate_image_labels(payload,payload['applications'][0])

    def test_image_config_digest_mismatch_is_blocked(self):
        payload=self.module.normalize_payload(self.payload())
        image=self.image('web','2'*64,'sha256:'+'1'*64)
        image['Config']['Labels']['org.cloudiff.config-digest']='x'*64
        with patch.object(self.module,'inspect_image',return_value=image):
            with self.assertRaisesRegex(self.module.DeploymentError,'image_label_mismatch'):
                self.module.validate_image_labels(payload,payload['applications'][0])

    def test_status_never_returns_environment_values(self):
        con=self.module.db();con.execute('''insert into deployments(
            deployment_id,project_slug,environment,build_job_id,plan_digest,build_plan_digest,config_revision,config_digest,
            toolchain_digest,archive_sha256,variables_digest,status,services_json,routes_json,error_json,created_at,updated_at
        ) values(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)''',(
            'dep_'+'a'*24,'demo','homologation','build_'+'b'*24,'d'*64,'e'*64,2,'c'*64,'t'*64,'f'*64,'a'*64,
            'failed','[]','[]','{}',1,1));con.commit();con.close()
        status=self.module.status_deployment('dep_'+'a'*24)
        self.assertFalse(status['variable_values_returned']);self.assertFalse(status['secrets_persisted'])
        self.assertNotIn('variables',status)

    def test_service_unit_is_local_restricted_and_docker_hardened(self):
        unit=UNIT.read_text()
        for marker in ('CLOUDIF_MULTISERVICE_DEPLOYMENT_EXECUTOR_HOST=10.62.91.2','CLOUDIF_MULTISERVICE_DEPLOYMENT_EXECUTOR_PORT=18230','ReadWritePaths=/var/lib/cloudif/multiservice-deployment-executor /run/cloudif-multiservice-deployment /var/run/docker.sock','IPAddressAllow=10.62.92.7/32','IPAddressAllow=10.62.91.2/32','IPAddressDeny=any','NoNewPrivileges=true','CapabilityBoundingSet='):
            self.assertIn(marker,unit)


if __name__=='__main__':unittest.main()
