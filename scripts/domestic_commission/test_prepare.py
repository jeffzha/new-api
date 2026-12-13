import copy
import json
from pathlib import Path
import tempfile
import unittest
import os
from unittest import mock

import prepare as p


def ops_fixture():
    return {'Image':'sha256:original','Config':{'User':'ops','Env':['OPS_CORE_COLLECTOR=0','OPS_NOTIFY=0','OPS_CATALOG_REFRESH=0',
            'OPS_STATION_WARMER=0','OPS_DATABASE_URL=postgres://protected/existing','COOKIE_NAME=unchanged'],
            'Entrypoint':['/app/ops'],'Cmd':None,'Hostname':'old','Labels':{'existing':'retained'}},
            'HostConfig':{'Binds':['/opt/new-api/releases/cn-commission-20261212/ops:/app/ops:ro',
                                 '/data/tokenops/agency-sync-archive:/var/lib/ops-sync-archive:ro'],
                          'PortBindings':{},'Mounts':None,'NanoCpus':500000000,'Memory':536870912,
                          'SecurityOpt':['no-new-privileges:true']},
            'NetworkSettings':{'Networks':{'new-api-seedance_edge':{},'tokenops-go-net':{}}}}


class PrepareTests(unittest.TestCase):
    @unittest.skipUnless(os.name == 'posix' and os.geteuid() == 0, 'Linux root permission integration')
    def test_only_client_bind_files_shared_with_unprivileged_ops_group(self):
        with tempfile.TemporaryDirectory() as folder:
            root = Path(folder)
            for relative in (*p.CLIENT_FILES, 'ca-key.pem', 'server/source-key.pem'):
                path = root/relative
                path.parent.mkdir(parents=True, exist_ok=True)
                path.write_bytes(b'fixture')
                path.chmod(0o600)
            with mock.patch.object(p, 'SECRETS', root):
                p.share_client_files()
                for relative in p.CLIENT_FILES:
                    info = p.client_file(root/relative).stat()
                    self.assertEqual((info.st_uid, info.st_gid, info.st_mode & 0o777), (0, 1000, 0o640))
                for relative in ('ca-key.pem', 'server/source-key.pem'):
                    info = (root/relative).stat()
                    self.assertEqual((info.st_uid, info.st_mode & 0o777), (0, 0o600))
                path = root/'ca.pem'
                path.chmod(0o644)
                with self.assertRaises(RuntimeError):
                    p.client_file(path)
                path.unlink()
                path.symlink_to(root/'ca-key.pem')
                with self.assertRaises(RuntimeError):
                    p.client_file(path)

    def test_ops_clones_only_candidate_specific_settings(self):
        source = ops_fixture()
        before = copy.deepcopy(source)
        candidate = p.ops_payload(source,'tokenops-finance-22463f3ce-blue')
        self.assertEqual(source,before)
        env = dict(x.split('=',1) for x in candidate['Env'])
        self.assertEqual(env['OPS_DATABASE_URL'],'postgres://protected/existing')
        self.assertEqual(env['COOKIE_NAME'],'unchanged')
        for key in ('OPS_CORE_COLLECTOR','OPS_NOTIFY','OPS_CATALOG_REFRESH','OPS_STATION_WARMER'):
            self.assertEqual(env[key],'0')
        self.assertEqual(env['OPS_DOMESTIC_COMMISSION_TENANT'],p.TENANT)
        self.assertEqual(env['OPS_DOMESTIC_COMMISSION_SOURCE_URL'],'https://172.19.0.1:18443')
        self.assertEqual(candidate['Image'],source['Image'])
        self.assertEqual(set(candidate['NetworkingConfig']['EndpointsConfig']),set(source['NetworkSettings']['Networks']))
        self.assertEqual(candidate['HostConfig']['Memory'],536870912)
        self.assertEqual(candidate['HostConfig']['SecurityOpt'],['no-new-privileges:true'])
        self.assertEqual(candidate['HostConfig']['NanoCpus'],250000000)
        self.assertEqual(candidate['HostConfig']['RestartPolicy']['Name'],'no')
        self.assertEqual(candidate['HostConfig']['Binds'][:2],source['HostConfig']['Binds'])
        self.assertEqual(len(candidate['HostConfig']['Binds']),5)
        self.assertFalse(any('ca-key' in x or 'source-key' in x for x in candidate['HostConfig']['Binds']))

    def test_ops_rejects_changed_background_binary_and_existing_finance(self):
        cases = []
        node = ops_fixture();node['Config']['User']='root';cases.append(node)
        node = ops_fixture();node['Config']['Env'][0]='OPS_CORE_COLLECTOR=1';cases.append(node)
        node = ops_fixture();node['Config']['Env'].append('OPS_DOMESTIC_COMMISSION_RECOVERY_ENABLED=1');cases.append(node)
        node = ops_fixture();node['HostConfig']['Binds'][0]='/other/ops:/app/ops:ro';cases.append(node)
        node = ops_fixture();node['HostConfig']['PortBindings']={'8765/tcp':[]};cases.append(node)
        node = ops_fixture();node['Config']['Entrypoint']=['/other'];cases.append(node)
        node = ops_fixture();node['Config']['Env'].append('OPS_GATEWAY_ID=overseas');cases.append(node)
        for node in cases:
            with self.subTest(node=node),self.assertRaises(ValueError):
                p.ops_payload(node,'tokenops-finance-22463f3ce-blue')
        with self.assertRaises(ValueError):
            p.ops_payload(ops_fixture(),'tokenops-formal')

    def test_lane_keeps_original_business_config_and_only_fact_consumer(self):
        source = {'Config':{'Env':['OPS_GATEWAY_ID=gateway-production','SQL_DSN=postgres://u:p@postgres/newapi',
                    'SOME_EXISTING_ROLE=unchanged','AGENCY_HUB_COMMISSION_PROCESSING_ENABLED=true',
                    'AGENCY_COMMISSION_SOURCE_LISTEN_ADDRESS=172.19.0.1:19999']}}
        before = copy.deepcopy(source)
        env = p.lane_environment(source,'172.18.0.2')
        self.assertEqual(source,before)
        self.assertEqual(env['SOME_EXISTING_ROLE'],'unchanged')
        self.assertEqual(env['AGENCY_HUB_COMMISSION_PROCESSING_ENABLED'],'false')
        self.assertEqual(env['AGENCY_COMMISSION_PROCESSING_ENABLED'],'false')
        self.assertEqual(env['AGENCY_HUB_FACT_PROJECTION_ENABLED'],'true')
        self.assertEqual(env['AGENCY_HUB_WITHDRAWALS_ENABLED'],'false')
        self.assertEqual(env['AGENCY_DOMESTIC_COMMISSION_PLAN_ENABLED'],'false')
        self.assertNotIn('AGENCY_COMMISSION_SOURCE_LISTEN_ADDRESS',env)
        parsed = p.urllib.parse.urlsplit(env['SQL_DSN'])
        self.assertEqual(parsed.netloc,'u:p@postgres')
        self.assertEqual(dict(p.urllib.parse.parse_qsl(parsed.query))['host'],'172.18.0.2')

    def test_source_database_scope_rejects_other_databases_and_regions(self):
        for raw,host in [('postgres://u:p@postgres/ops','172.18.0.2'),
                         ('postgres://u:p@foreign/newapi','172.18.0.2'),
                         ('postgres://u:p@postgres/newapi#fragment','172.18.0.2'),
                         ('sqlite://local/newapi','172.18.0.2'),
                         ('postgres://u:p@postgres/newapi','8.8.8.8')]:
            with self.subTest(raw=raw),self.assertRaises(ValueError):
                p.source_url(raw,host)

    def test_protected_env_does_not_interpolate_or_accept_line_injection(self):
        values = {'A':'dollar$percent%literal','B':'quoted"slash'+chr(92)+'value'}
        encoded = p.safe_env(values).decode()
        self.assertEqual(encoded.splitlines()[0],'A="dollar$percent%literal"')
        self.assertEqual(encoded.splitlines()[1],'B="quoted'+chr(92)+'"slash'+chr(92)*2+'value"')
        self.assertTrue(encoded.endswith(chr(10)))
        for values in ({'A':'x'+chr(10)+'B=oops'},{'A':'x'+chr(0)}, {'A-B':'bad'}):
            with self.assertRaises(ValueError):
                p.safe_env(values)

    def test_unit_does_not_start_broad_background_or_enable_plan(self):
        text = p.unit(p.ROOT/'agency-hub',p.ROOT/'lane.env','Test lane','consume-domestic-commission',130).decode()
        self.assertIn('ExecStart='+str(p.ROOT)+'/agency-hub consume-domestic-commission',text)
        self.assertIn('TimeoutStopSec=130',text)
        self.assertIn('CPUQuota=10%',text)
        self.assertNotIn('ExecStartPre=',text)
        self.assertNotIn('migrate',text)
        with self.assertRaises(ValueError):
            p.unit(p.ROOT/'agency-hub',p.ROOT/'lane.env','Unsafe','serve')
        with self.assertRaises(ValueError):
            p.unit('/tmp/path with spaces',p.ROOT/'lane.env','Unsafe')

    def test_existing_protected_files_cannot_be_overwritten(self):
        with tempfile.TemporaryDirectory() as folder:
            path=Path(folder)/'protected'
            p.write_new(path,b'first')
            with self.assertRaises(FileExistsError):
                p.write_new(path,b'changed')
            self.assertEqual(path.read_bytes(),b'first')

    def test_manifest_requires_current_sources_and_domestic_scope(self):
        manifest={'scope':'domestic-commission-finance-candidates','tenant':p.TENANT,'opsRevision':p.OPS_REVISION,
                  'gatewayRevision':'1'*40,'sdkSha256':'2'*64,'databaseId':'3'*64,
                  'gateway':{'source':'cn-gateway-commission-2e3c39963-blue','id':'4'*64},
                  'hub':{'source':'cn-agency-d8ace7402-worker','id':'5'*64},
                  'ops':{'sources':['tokenops-commission-22463f3ce-blue','tokenops-commission-22463f3ce-green'],'ids':['6'*64,'7'*64]},
                  'publicProbes':['https://gateway.nexus-reach.com/api/status','https://ops.nexus-reach.com/healthz']}
        self.assertEqual(p.require_manifest(manifest),manifest)
        for key,value in [('tenant','overseas'),('gatewayRevision','unknown'),('opsRevision','0'*40)]:
            wrong=copy.deepcopy(manifest);wrong[key]=value
            with self.assertRaises(ValueError):
                p.require_manifest(wrong)


if __name__=='__main__':
    unittest.main(verbosity=2)
