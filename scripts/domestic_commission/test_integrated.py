import copy
from datetime import datetime, timedelta, timezone
import json
import os
from pathlib import Path
import tempfile
import unittest

import integrated as release
import ops_route as route


NETWORK = '172.19.0.0/16'
SLOTS = ['tokenops-product-abc-blue', 'tokenops-product-abc-green']
PRIOR = 'tokenops-finance-22463f3ce-green'


def fixture():
    settings = dict(release.gateway_settings(NETWORK), OPS_GATEWAY_ID='gateway-production')
    return {'Id': 'a'*64, 'State': {'Status': 'running'}, 'HostConfig': {},
            'Config': {'Env': [k+'='+v for k, v in settings.items()]},
            'NetworkSettings': {'Networks': {'edge': {'IPAddress': '172.19.0.5'}}}}


class IntegratedTest(unittest.TestCase):
    def test_selected_only_exit_is_bound_to_same_protected_invocation(self):
        unit = 'domestic-commission-selected.service'
        base = dict(Id=unit, FragmentPath='/etc/systemd/system/'+unit, InvocationID='a'*32,
                    ActiveState='active', SubState='running', MainPID='117', ControlPID='0',
                    LoadState='loaded', UnitFileState='enabled', KillSignal='15', Result='success',
                    Job='', TriggeredBy='', NeedDaemonReload='no', NRestarts='0', Restart='on-failure',
                    DropInPaths='', StateChangeTimestampMonotonic='1622')
        guarded = dict(base, Restart='no', DropInPaths=release.SELECTED_HOLD)
        stopped = dict(guarded, ActiveState='inactive', SubState='dead', MainPID='0',
                       ExecMainCode='1', ExecMainStatus='0', StateChangeTimestampMonotonic='2467')
        hold = Path(__file__).with_name('selected-handoff.conf.template').read_text(encoding='utf-8').encode()
        options = dict(invocation='a'*32, pid=117, hold=hold)
        self.assertTrue(release.check_selected_handoff(base, guarded, stopped, **options)['systemdExitOnly'])
        for stage, changes in [(0, dict(MainPID='118')), (1, dict(InvocationID='b'*32)),
                               (1, dict(NeedDaemonReload='yes')), (1, dict(Restart='on-failure')),
                               (1, dict(StateChangeTimestampMonotonic='1623')), (2, dict(InvocationID='')),
                               (2, dict(Job='33')), (2, dict(NRestarts='1')), (2, dict(ControlPID='111')),
                               (2, dict(ExecMainStatus='15')), (2, dict(Result='timeout')),
                               (2, dict(StateChangeTimestampMonotonic='1622')), (2, dict(DropInPaths=''))]:
            snapshots = [base, guarded, stopped]
            snapshots[stage] = snapshots[stage] | changes
            with self.subTest(stage=stage, changes=changes), self.assertRaises(ValueError):
                release.check_selected_handoff(*snapshots, **options)
        for partial in (b'[Service]\nRestart=no\n', hold.split(b'ExecCondition=')[0]):
            with self.assertRaises(ValueError):
                release.check_selected_handoff(base, guarded, stopped, **dict(options, hold=partial))

    def test_legacy_exit_rejects_wrong_slot_restart_and_abnormal_exit(self):
        run = release.LegacyHubRun('cn-agency-legacy-worker', 'a'*64, 'sha256:'+'b'*64,
                                   '2026-12-10T02:38:52.515513263Z', 0, 101, 102, 'c'*64, 'd'*64)
        node = dict(Id=run.container_id, Name='/'+run.name, Image=run.image, RestartCount=0,
                    Config=dict(Env=['OPS_GATEWAY_ID=gateway-production', 'AGENCY_HUB_INSTANCE_ID='+run.name,
                                     'AGENCY_HUB_BACKGROUND_DISABLED=false']),
                    HostConfig=dict(Init=True, AutoRemove=False, RestartPolicy={'Name': 'no'}),
                    State=dict(Status='running', Running=True, Pid=101, StartedAt=run.started,
                               ExitCode=0, Error='', OOMKilled=False, Paused=False, Restarting=False, Dead=False))
        for running in (True, False):
            if not running:
                node['State'].update(Status='exited', Running=False, Pid=0)
            run.check(node, running)
            for changes in [dict(Name='/replacement'), dict(Id='1'*64), dict(Image='sha256:'+'2'*64),
                            dict(RestartCount=1), dict(Config=dict(Env=node['Config']['Env']+['OPS_GATEWAY_ID=foreign'])),
                            dict(Config=dict(Env=node['Config']['Env']+['AGENCY_HUB_HANDOFF_DIR=/new'])),
                            dict(HostConfig=node['HostConfig'] | {'RestartPolicy': {'Name': 'unless-stopped'}})]:
                with self.subTest(running=running, field=list(changes)), self.assertRaises(ValueError):
                    run.check(node | changes, running)
            for key, value in [('StartedAt', '2026-12-15T01:00:00Z'), ('ExitCode', 137), ('Error', 'failed'),
                               ('Running', not running), ('Pid', 201), ('OOMKilled', True), ('Dead', True),
                               ('Restarting', True), ('Paused', True)]:
                with self.subTest(running=running, field=key), self.assertRaises(ValueError):
                    run.check(node | {'State': node['State'] | {key: value}}, running)

    @unittest.skipUnless(os.name == 'posix' and os.geteuid() == 0, 'Linux release file permissions')
    def test_hub_bridge_separate_versions_and_current_run_only(self):
        start = datetime(2026, 12, 14, 10, tzinfo=timezone.utc)
        end = start + timedelta(minutes=4)
        versions = {'deliver': 'c'*64, 'binding-watch': 'c'*64, 'review': 'd'*64, 'project': 'e'*64}
        receipts = {role: (f'{role}.json', dict(mode='read-only', region='domestic-product',
                    bindingReady=True, storagePreviewReady=True, containerId='a'*64, bridgeSha256='b'*64,
                    workerSha256=version, tenant=route.TENANT, gateway=release.GATEWAY,
                    observedAt=(start + timedelta(seconds=i)).isoformat()))
                    for i, (role, version) in enumerate(versions.items(), 1)}

        def verify(records):
            with tempfile.TemporaryDirectory() as folder:
                paths = {}
                for role, (file, record) in records.items():
                    path = Path(folder).resolve() / file
                    paths[role] = path
                    path.write_text(json.dumps(record))
                    path.chmod(0o600)
                return release.check_bridge_receipts('a'*64, 'b'*64, versions, paths, started=start, checked=end)

        self.assertEqual(verify(receipts)['bridgeReceiptsChecked'], 4)
        with self.assertRaises(ValueError):
            verify({k: v for k, v in receipts.items() if k != 'project'})
        for field, bad in [('tenant', 'other'), ('gateway', 'overseas'), ('containerId', '1'*64),
                           ('workerSha256', versions['review']), ('bridgeSha256', '2'*64),
                           ('bindingReady', 1), ('storagePreviewReady', False), ('mode', 'write'),
                           ('observedAt', start.isoformat()), ('observedAt', (end + timedelta(seconds=1)).isoformat())]:
            changed = copy.deepcopy(receipts)
            changed['project'][1][field] = bad
            with self.subTest(field=field, bad=bad), self.assertRaises(ValueError):
                verify(changed)
        for file, record in [(receipts['deliver'][0], receipts['binding-watch'][1]),
                             (receipts['binding-watch'][0], receipts['deliver'][1])]:
            with self.assertRaises(ValueError):
                verify(receipts | {'binding-watch': (file, record)})

    def test_paired_routes_preserve_ordinary_traffic_and_require_exact_prior(self):
        ordinary = {'handle': [{'handler': 'reverse_proxy', 'upstreams': [{'dial': s+':8765'} for s in SLOTS]}]}
        host = {'match': [{'host': [route.HOST]}], 'handle': [{'handler': 'subroute', 'routes': [
            route.desk_route(route.TENANT, PRIOR), route.finance_route(route.TENANT, PRIOR), ordinary]}]}
        start = 'ops.nexus-reach.com {\n    handle {\n        reverse_proxy ordinary:8765\n    }\n}\n'
        other = 'example.net {\n    reverse_proxy other:80\n}\n'
        text = route.paired_caddyfile(start + other, route.TENANT, PRIOR)
        snapshot = copy.deepcopy(host)
        new_host, new_text = route.paired_routes(host, text, route.TENANT, PRIOR, SLOTS[0], SLOTS)
        self.assertEqual(host, snapshot)
        self.assertTrue(new_text.endswith(other))
        self.assertNotIn(PRIOR, new_text)
        self.assertEqual(new_text.count('lb_try_duration 0s'), 3)
        self.assertEqual(new_host['handle'][0]['routes'], [route.desk_route(route.TENANT, SLOTS[0]),
            route.finance_route(route.TENANT, SLOTS[0]), ordinary])
        self.assertEqual(route.paired_routes(new_host, new_text, route.TENANT, SLOTS[0], SLOTS[0], SLOTS), (new_host, new_text))
        for old, src, target in [(new_host, text, SLOTS[1]), (host, new_text, SLOTS[1]), (host, text, PRIOR),
                                 (host, text.replace('lb_try_duration 0s', 'lb_try_duration 5s'), SLOTS[1])]:
            with self.assertRaises(ValueError):
                route.paired_routes(old, src, route.TENANT, PRIOR, target, SLOTS)

    def test_domestic_only_no_new_switches_or_published_ports(self):
        settings = release.ops_settings(route.TENANT)
        self.assertFalse(any(k.endswith('_ENABLED') for k in settings))
        with self.assertRaises(ValueError):
            release.ops_settings('foreign')
        for network in ['0.0.0.0/0', '169.254.0.0/16', '172.19.0.0/24x', '8.8.8.0/24']:
            with self.assertRaises(ValueError):
                release.gateway_settings(network)
        for patch in [{'Id': 'b'*64}, {'State': {'Status': 'exited'}}, {'Config': {'Env': []}},
                      {'HostConfig': {'NetworkMode': 'host'}}, {'HostConfig': {'PortBindings': {'18443/tcp': [{}]}}}]:
            with self.assertRaises(ValueError):
                release.source_record(fixture() | patch, 'a'*64, 'edge', NETWORK, 1)

    @unittest.skipUnless(os.name == 'posix' and os.geteuid() == 0, 'Linux release file permissions')
    def test_source_probe_drift_and_forward_rollback(self):
        with tempfile.TemporaryDirectory() as folder:
            root = Path(folder)
            root.chmod(0o750)
            node = fixture()
            current = root / 'current'
            def probe(node_id, endpoint):
                self.assertEqual(node['Id'], node_id)
                self.assertEqual('https://' + node['NetworkSettings']['Networks']['edge']['IPAddress'] + ':18443', endpoint)
                return {'source_ready': True, 'tenant': route.TENANT, 'gateway': release.GATEWAY}
            def switch(expected, apply=True, check=probe):
                return release.switch_source(root, expected, node, node['Id'], 'edge', NETWORK, check, apply=apply)
            preview = switch(None, False)
            self.assertFalse(current.exists())
            self.assertEqual(switch(None), preview)
            self.assertEqual(current.stat().st_mode & 0o777, 0o640)
            node['Id'] = 'b'*64
            node['NetworkSettings']['Networks']['edge']['IPAddress'] = '172.19.0.8'
            with self.assertRaises(ValueError):
                switch(preview, check=lambda *_: {})
            self.assertEqual(current.read_bytes(), preview)
            with current.open('rb') as old:
                second = switch(preview)
                self.assertEqual(old.read(), preview)
            self.assertEqual(current.read_bytes(), second)
            with self.assertRaises(ValueError):
                switch(preview)
            node = fixture()
            self.assertEqual(switch(second), preview.replace(b' 1 ', b' 3 '))


if __name__ == '__main__':
    unittest.main()
