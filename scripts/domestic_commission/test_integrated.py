import copy
from datetime import datetime, timedelta, timezone
import json
import os
from pathlib import Path
import tempfile
import unittest
from unittest.mock import Mock, mock_open, patch

import integrated as release
import legacy_postgres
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
    def test_restart_guard_requires_all_adapters_before_any_update(self):
        def forbidden(*args):
            self.fail('must not access a container without all adapters')
        for db, change, check in [(None, forbidden, forbidden), (object(), None, forbidden), (object(), forbidden, None)]:
            guard = release.LegacyRestartGuard(change, check)
            with self.assertRaisesRegex(ValueError, 'adapters'):
                with release.observe_legacy_exit(None, forbidden, postgres=db, restart_guard=guard):
                    self.fail('unexpected restart policy scope')

    @unittest.skipUnless(os.name == 'posix', 'Linux release process identities')
    def test_restart_guard_recovers_lost_ack_only_before_exit(self):
        run = release.LegacyHubRun('cn-agency-test-worker', 'a'*64, 'sha256:'+'b'*64,
                                   '2026-01-01T00:00:00Z', 0, 101, 102, 'c'*64, 'd'*64)
        node = dict(Id=run.container_id, Name='/'+run.name, Image=run.image, RestartCount=0, ExecIDs=[],
                    Config=dict(Env=['OPS_GATEWAY_ID=gateway-production', 'AGENCY_HUB_INSTANCE_ID='+run.name,
                                     'AGENCY_HUB_BACKGROUND_DISABLED=false']),
                    HostConfig=dict(Init=True, AutoRemove=False, RestartPolicy={'Name': 'unless-stopped'}),
                    State=dict(Status='running', Running=True, Pid=101, StartedAt=run.started,
                               ExitCode=0, Error='', OOMKilled=False, Paused=False, Restarting=False, Dead=False))
        calls = []

        def update(cid, policy):
            self.assertEqual(cid, run.container_id)
            calls.append(policy)
            node['HostConfig']['RestartPolicy']['Name'] = policy
            if len(calls) == 1:
                raise TimeoutError('ack lost')

        guard = release.LegacyRestartGuard(update, lambda old: old == run)
        child = Mock()
        child.read_text.return_value = '102'
        with (patch('integrated.os.pidfd_open', side_effect=[21, 22, 23, 24]), patch('integrated.os.close'),
              patch('integrated.select.poll') as poll, patch('integrated._check_private_processes'),
              patch('integrated.os.path.samefile', side_effect=lambda a, b: str(b) != '/proc/self/ns/pid'),
              patch('integrated.Path.glob', return_value=[child]),
              patch('builtins.open', mock_open()), patch('integrated.hashlib.file_digest') as digest):
            poll.return_value.poll.return_value = []
            digest.return_value.hexdigest.side_effect = [run.init_sha256, run.hub_sha256]*2
            with self.assertRaises(TimeoutError):
                with release.observe_legacy_exit(run, lambda _: node, postgres=Mock(), restart_guard=guard):
                    self.fail('failed update returned success')
            self.assertEqual(calls, ['no', 'unless-stopped'])
            with self.assertRaisesRegex(ValueError, 'exit pending'):
                with release.observe_legacy_exit(run, lambda _: node, postgres=Mock(), restart_guard=guard) as verify:
                    verify.before_exit()
            self.assertEqual(calls, ['no', 'unless-stopped', 'no'])

    @patch('legacy_postgres._hub_sockets', return_value={('172.19.0.5', 41900)})
    def test_legacy_pg_exit_requires_fresh_primary_and_no_late_sessions(self, _ports):
        source = '172.19.0.5'
        active = [37, 'start', 'gateway', source, 41900, True]
        first = ['123', 'boot', 'gateway', 5432, 15, True, 45, 't1', [active]]
        last = first[:6] + [47, 't2', []]
        def check(sample):
            replies = iter((first, sample))
            db = legacy_postgres.PostgresExit(lambda _: json.dumps(next(replies)), sources=[source],
                                             server='172.19.0.3', port=5432, database='gateway')
            db.pin_idle(1234)
            return db.check_gone()

        self.assertTrue(check(last)['postgresExitObserved'])
        for index, value in [(0, 'other-cluster'), (1, 'restart'), (2, 'wrong'), (3, 6432), (4, 16),
                             (5, False), (8, None), (8, [active]), (8, [[99, 'late', 'gateway', source, 42001, True]])]:
            row = last.copy()
            row[index] = value
            with self.subTest(index=index, value=value), self.assertRaises(ValueError):
                check(row)
        with self.assertRaises(ValueError):
            check(first[:-1] + [[]])

    @patch('legacy_postgres._hub_sockets')
    def test_legacy_pg_exit_rejects_empty_changed_or_busy_connections(self, ports):
        source = '172.19.0.5'
        idle = [37, 'start', 'gateway', source, 41900, True]
        for sessions in ([], [idle[:-1]+[False]], [idle, idle], [idle[:-2]+[41901, True]], [idle]):
            data = ['123', 'boot', 'gateway', 5432, 15, True, 45, 't1', sessions]
            db = legacy_postgres.PostgresExit(lambda _: json.dumps(data), sources=[source],
                                             server='172.19.0.3', port=5432, database='gateway')
            ports.side_effect = [{(source, 41900)}, {(source, 41901)}]
            with self.subTest(sessions=sessions), self.assertRaises(ValueError):
                db.pin_idle(1234)
            with self.assertRaises(ValueError):
                db.check_gone()

    def test_legacy_postgres_observes_all_attached_networks(self):
        node = fixture()
        db = legacy_postgres.PostgresExit(None, sources=['172.19.0.5', '172.20.0.5'],
                                         server='172.19.0.3', port=5432, database='gateway')
        with self.assertRaises(ValueError):
            db.check_addresses(node)
        node['NetworkSettings']['Networks']['internal'] = dict(IPAddress='172.20.0.5')
        db.check_addresses(node)
        for change in (dict(IPAddress='172.20.0.9'), dict(IPAddress='172.20.0.5', GlobalIPv6Address='fd00::2')):
            node['NetworkSettings']['Networks']['internal'] = change
            with self.assertRaises(ValueError):
                db.check_addresses(node)

    def selected_run(self):
        unit = 'domestic-commission-selected.service'
        base = dict(Id=unit, FragmentPath='/etc/systemd/system/'+unit, InvocationID='a'*32,
                    HostBootID='12345678-1111-2222-3333-123456789abc', ConditionResult='yes',
                    ExecMainStartTimestampMonotonic='1620', ExecMainExitTimestampMonotonic='0',
                    ActiveState='active', SubState='running', MainPID='117', ControlPID='0',
                    LoadState='loaded', UnitFileState='enabled', KillSignal='15', Result='success',
                    Job='', TriggeredBy='', NeedDaemonReload='no', NRestarts='0', Restart='on-failure',
                    DropInPaths='', StateChangeTimestampMonotonic='1622')
        guarded = dict(base, Restart='no', DropInPaths=release.SELECTED_HOLD)
        stopped = dict(guarded, ActiveState='inactive', SubState='dead', MainPID='0',
                       ExecMainExitTimestampMonotonic='2460',
                       ExecMainCode='1', ExecMainStatus='0', StateChangeTimestampMonotonic='2467')
        hold = Path(__file__).with_name('selected-handoff.conf.template').read_text(encoding='utf-8').encode()
        options = dict(invocation='a'*32, pid=117, hold=hold)
        return base, guarded, stopped, options

    def test_selected_only_exit_is_bound_to_same_protected_invocation(self):
        base, guarded, stopped, options = self.selected_run()
        hold = options['hold']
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

    def test_selected_restoration_needs_fresh_stable_process_after_same_guarded_exit(self):
        base, guarded, stopped, options = self.selected_run()
        options['boot_id'] = base['HostBootID']
        before = dict(stopped, ConditionResult='no')
        restored = dict(base, InvocationID='b'*32, MainPID='128', ExecMainStartTimestampMonotonic='3010',
                        StateChangeTimestampMonotonic='3055')
        rows = [base, guarded, stopped, before, restored, dict(restored, CPUUsageNSec='4110')]
        for row, observed in zip(rows, ('1800', '2000', '2500', '2700', '3100', '4003100')):
            row['ObservedMonotonic'] = observed
        proof = release.check_selected_recovery(*rows, **options)
        self.assertTrue(proof['systemdRecoveryOnly'])
        self.assertEqual((proof['invocation'], proof['pid']), ('b'*32, 128))
        for stage, changes in [(0, dict(HostBootID='')), (1, dict(ExecMainStartTimestampMonotonic='1619')),
                               (2, dict(ExecMainExitTimestampMonotonic='0')), (3, dict(MainPID='118')),
                               (3, dict(StateChangeTimestampMonotonic='2477')), (3, dict(ExecMainStatus='1')),
                               (3, dict(ExecMainExitTimestampMonotonic='2461')), (4, dict(HostBootID='other')),
                               (1, dict(ObservedMonotonic='1800')), (3, dict(ObservedMonotonic='3040')),
                               (5, dict(ObservedMonotonic='4003099')), (4, dict(ObservedMonotonic='3040')),
                               (4, dict(DropInPaths=release.SELECTED_HOLD)), (4, dict(Restart='no')),
                               (5, dict(Job='33')), (5, dict(InvocationID='c'*32)), (5, dict(NRestarts='1')),
                               (5, dict(ExecMainExitTimestampMonotonic='4011')), (5, dict(ConditionResult='no'))]:
            invalid = rows.copy()
            invalid[stage] = rows[stage] | changes
            with self.subTest(stage=stage, changes=changes), self.assertRaises(ValueError):
                release.check_selected_recovery(*invalid, **options)
        for changes in (dict(InvocationID='a'*32), dict(MainPID='117'), dict(ExecMainStartTimestampMonotonic='2450'),
                        dict(StateChangeTimestampMonotonic='3000')):
            with self.subTest(changes=changes), self.assertRaises(ValueError):
                release.check_selected_recovery(*rows[:4], restored | changes, rows[-1] | changes, **options)

    def test_legacy_exit_rejects_wrong_slot_restart_and_abnormal_exit(self):
        run = release.LegacyHubRun('cn-agency-legacy-worker', 'a'*64, 'sha256:'+'b'*64,
                                   '2026-12-10T02:38:52.515513263Z', 0, 101, 102, 'c'*64, 'd'*64)
        node = dict(Id=run.container_id, Name='/'+run.name, Image=run.image, RestartCount=0, ExecIDs=None,
                    Config=dict(Env=['OPS_GATEWAY_ID=gateway-production', 'AGENCY_HUB_INSTANCE_ID='+run.name,
                                     'AGENCY_HUB_BACKGROUND_DISABLED=false']),
                    HostConfig=dict(Init=True, AutoRemove=False, RestartPolicy={'Name': 'no'}),
                    State=dict(Status='running', Running=True, Pid=101, StartedAt=run.started,
                               ExitCode=0, Error='', OOMKilled=False, Paused=False, Restarting=False, Dead=False))
        for running in (True, False):
            if not running:
                node['State'].update(Status='exited', Running=False, Pid=0)
            run.check(node, running)
            run.check(node | {'ExecIDs': []}, running)
            with self.assertRaisesRegex(ValueError, 'Docker exec'):
                run.check({k: v for k, v in node.items() if k != 'ExecIDs'}, running)
            for changes in [dict(Name='/replacement'), dict(Id='1'*64), dict(Image='sha256:'+'2'*64),
                            dict(ExecIDs=['f'*64]), dict(ExecIDs=''),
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
        start = datetime.now(timezone.utc) - timedelta(minutes=5)
        end = start + timedelta(minutes=4)
        hub_start = (start - timedelta(seconds=10)).isoformat()
        hub = dict(Id='a'*64, State=dict(StartedAt=hub_start, Pid=41, Status='running', Running=True,
                                         Restarting=False, Paused=False))
        manager = dict(service='ops-agency-deliver.service', pid=35, invocation='f'*32)
        active = ('Id=ops-agency-deliver.service\nActiveState=active\nSubState=running\nMainPID=35\n'
                  'NeedDaemonReload=no\nInvocationID=' + manager['invocation'] + '\n')
        versions = {'deliver': 'c'*64, 'binding-watch': 'c'*64, 'review': 'd'*64, 'project': 'e'*64}
        receipts = {role: (f'{role}.json', dict(mode='read-only', region='domestic-product',
                    bindingReady=True, storagePreviewReady=True, containerId='a'*64, bridgeSha256='b'*64,
                    previewOnly=False, bridgeProfileSha256='7'*64,
                    workerSha256=version, tenant=route.TENANT, gateway=release.GATEWAY,
                    handoffRole=role, hubStartedAt=hub_start, hubPid=41,
                    observedAt=(start + timedelta(seconds=i)).isoformat()))
                    for i, (role, version) in enumerate(versions.items(), 1)}
        receipts['binding-watch'][1]['deliveryRun'] = manager

        def verify(records, units=(active, active), nodes=(hub, hub), profile='7'*64):
            with tempfile.TemporaryDirectory() as folder, patch('integrated.subprocess.check_output', side_effect=units):
                paths = {}
                for role, (file, record) in records.items():
                    path = Path(folder).resolve() / file
                    paths[role] = path
                    path.write_text(json.dumps(record))
                    path.chmod(0o600)
                live = iter(nodes)
                return release.check_bridge_receipts('a'*64, 'b'*64, versions, paths, started=start, checked=end,
                                                     inspect_hub=lambda cid: next(live), original_profile=profile)

        proof = verify(receipts)
        self.assertEqual(proof['bridgeReceiptsChecked'], 4)
        self.assertEqual(proof['bridgeProfileSha256'], '7'*64)
        for incorrect in (None, '', '7'*63, '8'*64):
            with self.subTest(profile=incorrect), self.assertRaisesRegex(ValueError, 'profile'):
                verify(receipts, profile=incorrect)
        for role in versions:
            for key, invalid in [('previewOnly', True), ('previewOnly', 0), ('previewOnly', 'false'),
                                 ('previewOnly', None), ('bridgeProfileSha256', None), ('bridgeProfileSha256', '9'*64)]:
                changed = copy.deepcopy(receipts)
                if invalid is None:
                    del changed[role][1][key]
                else:
                    changed[role][1][key] = invalid
                with self.subTest(role=role, key=key, value=invalid), self.assertRaisesRegex(ValueError, 'profile'):
                    verify(changed)
        with self.assertRaises(ValueError):
            verify({k: v for k, v in receipts.items() if k != 'project'})
        for field, bad in [('tenant', 'other'), ('gateway', 'overseas'), ('containerId', '1'*64),
                           ('hubStartedAt', start.isoformat()), ('hubPid', 42), ('handoffRole', 'review'),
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
        # A second successful preflight has a unique file and timestamp and
        # the same worker hash, but never checked the actual delivery process.
        for changes in [dict(handoffRole='deliver'), dict(deliveryRun=manager | {'pid': 36}),
                        dict(deliveryRun=manager | {'invocation': '1'*32}), {}]:
            changed = copy.deepcopy(receipts)
            live = changed['binding-watch'][1]
            del live['deliveryRun']
            live.update(changes)
            with self.subTest(changes=changes), self.assertRaises(ValueError):
                verify(changed)
        for unit in [active.replace('35', '36'), active.replace('f'*32, '1'*32), active.replace('=no', '=yes'),
                     active.replace('=active', '=inactive'), active + 'MainPID=35\n']:
            with self.subTest(unit=unit), self.assertRaises(ValueError):
                verify(receipts, units=(active, unit))
        with self.assertRaises(ValueError):
            verify(receipts, nodes=(hub, hub | {'State': hub['State'] | {'Pid': 42}}))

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
