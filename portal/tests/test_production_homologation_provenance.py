from __future__ import annotations
import hashlib,hmac,importlib.util,json,sqlite3,sys,tempfile,unittest
from pathlib import Path
from unittest.mock import patch
ROOT=Path(__file__).resolve().parents[2]
TARGET=ROOT/'components/runtime/current-apps/production-homologation-executor-current/cloudif-production-homologation-executor.py'
def load():
 spec=importlib.util.spec_from_file_location('homologation_provenance_test',TARGET);module=importlib.util.module_from_spec(spec);assert spec.loader;sys.modules[spec.name]=module;spec.loader.exec_module(module);return module
class HomologationProvenanceGateTests(unittest.TestCase):
 def setUp(self):
  self.module=load();self.tmp=tempfile.TemporaryDirectory();self.module.DB=str(Path(self.tmp.name)/'state.sqlite3');self.module.ALLOWED_PROJECT='demo'
 def tearDown(self):self.tmp.cleanup()
 def payload(self):
  canonical={'action':'deployment.production.homologation.deploy','project_slug':'demo','build_id':'build_'+'1'*24,'artifact_image_id':'sha256:'+'2'*64,'immutable_source_digest':'3'*64,'attestation_signature':'4'*64,'target':'production-homologation','atomic_switch':True}
  digest=hashlib.sha256(json.dumps(canonical,sort_keys=True,separators=(',',':')).encode()).hexdigest();return {key:value for key,value in canonical.items() if key not in {'action','target','atomic_switch'}}|{'homologation_digest':digest,'execution_id':'exe_'+'5'*24}
 def test_broker_forwards_complete_approved_provenance(self):
  source=(ROOT/'components/control-plane/current-apps/deployment-broker-current/cloudif-deployment-broker.py').read_text()
  for field in ("'build_id':op['build_id']","'immutable_source_digest':op['immutable_source_digest']","'attestation_signature':op['attestation_signature']","'homologation_digest':pl['homologation_digest']"):
   self.assertIn(field,source)
 def test_contract_rejects_legacy_reduced_payload(self):
  with self.assertRaisesRegex(ValueError,'invalid_request'):self.module.homologation_material({'project_slug':'demo','artifact_image_id':'sha256:'+'2'*64,'execution_id':'exe_'+'5'*24})
 def test_contract_binds_build_source_signature_and_image(self):
  value=self.module.homologation_material(self.payload());self.assertRegex(value['provenance_digest'],r'^[0-9a-f]{64}$');self.assertEqual(value['build_id'],'build_'+'1'*24)
  changed=self.payload();changed['immutable_source_digest']='6'*64
  with self.assertRaisesRegex(ValueError,'homologation_digest_mismatch'):self.module.homologation_material(changed)
 def test_schema_migrates_existing_database_without_dropping_history(self):
  con=sqlite3.connect(self.module.DB);con.execute('CREATE TABLE releases(id INTEGER PRIMARY KEY AUTOINCREMENT,execution_id TEXT UNIQUE,project_slug TEXT,image_id TEXT,container_name TEXT,status TEXT,created_at INTEGER,activated_at INTEGER,removed_at INTEGER,previous_release_id INTEGER,health_sha256 TEXT,result_json TEXT)');con.execute("insert into releases(execution_id,project_slug) values('old','demo')");con.commit();con.close()
  con=self.module.db();cols={row[1] for row in con.execute('pragma table_info(releases)')};self.assertTrue({'build_id','immutable_source_digest','attestation_signature','homologation_digest','provenance_digest'}.issubset(cols));self.assertEqual(con.execute('select count(*) from releases').fetchone()[0],1)
 def test_idempotency_rejects_same_execution_with_different_provenance(self):
  payload=self.payload();material=self.module.homologation_material(payload);con=self.module.db();con.execute('insert into releases(execution_id,project_slug,image_id,container_name,status,created_at,activated_at,removed_at,previous_release_id,health_sha256,result_json,build_id,immutable_source_digest,attestation_signature,homologation_digest,provenance_digest) values(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)',(payload['execution_id'],'demo',payload['artifact_image_id'],'c','active',1,1,0,None,'h','{}',payload['build_id'],payload['immutable_source_digest'],payload['attestation_signature'],payload['homologation_digest'],'0'*64));con.commit();con.close()
  with patch.object(self.module,'image_proof',return_value={'id':payload['artifact_image_id'],'user':'65532'}):
   with self.assertRaisesRegex(ValueError,'execution_provenance_mismatch'):self.module.deploy(payload)
 def test_image_proof_requires_exact_digest(self):
  inspected=[{'Id':'sha256:'+'9'*64,'Config':{'User':'65532:65532'}}]
  with patch.object(self.module.subprocess,'check_output',return_value=json.dumps(inspected)):
   with self.assertRaisesRegex(ValueError,'image_digest_mismatch'):self.module.image_proof('sha256:'+'2'*64)
if __name__=='__main__':unittest.main()