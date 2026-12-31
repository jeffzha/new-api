import copy
import hashlib
import json
from pathlib import Path
import sys
import tempfile
import unittest
from unittest.mock import patch

import gateway_private_dns as cli
import gateway_refund_fleet as fleet


def write(path, doc):
    data = json.dumps(doc).encode()
    path.write_bytes(data)
    return hashlib.sha256(data).hexdigest()


class ProtectedRouting(unittest.TestCase):
    def setUp(self):
        wd = tempfile.TemporaryDirectory()
        self.addCleanup(wd.cleanup)
        self.root = Path(wd.name)
        self.record = self.root / 'releases' / fleet.RECORD
        self.record.parent.mkdir()
        self.marker = self.record.with_name('gateway-routing-mode.json')
        (self.root / '.gateway-blue-green.lock').touch()
        self.dns = self.root / 'dns'
        self.dns.mkdir()
        for name in ('hosts', 'weights', 'Corefile'):
            (self.dns / name).write_text('old\n')
        net = 'new-api-seedance_edge'
        common = dict(caddyId='e'*64, caddyConfigSha256=hashlib.sha256(b'{}').hexdigest(),
                      network=net, dnsConfig=str(self.dns))
        self.mark = dict(common, mode='private-dns', caddy='edge', dns='dns',
                         snapshotSite='gateway-production', prepared={})
        self.doc = dict(common, refundFix=fleet.FIX, site='gateway-production', slots={}, dnsId='d'*64,
                        corefileSha256=hashlib.sha256(b'old\n').hexdigest())
        self.nodes = {'edge': {'Id': common['caddyId'], 'State': {'Pid': 'self'},
                               'NetworkSettings': {'Networks': {net: {'NetworkID': 'lab'}}}},
                      'dns': dict(Id='d'*64, State=dict(Running=True), Mounts=[dict(
                          Source=str(self.dns), Destination='/config', Type='bind', RW=False)])}
        for i, role in enumerate(fleet.SLOTS, 1):
            name = 'cn-' + role
            self.mark[role] = name
            pin = dict(containerId=str(i)*64, imageId='sha256:'+'a'*64, revision='b'*40,
                       binarySha256='c'*64, manifest='4'*64)
            asset = self.root / (role + '-assets')
            index = self.root / (role + '-indexes')
            self.mark['prepared'][role] = dict(containerId=pin['containerId'], imageId=pin['imageId'],
                                               assetsReceipt=str(asset), indexesReceipt=str(index))
            self.doc['slots'][role] = dict(pin, address='10.2.0.'+str(i), container=name,
                releaseDir=str(self.root), readyForTraffic=True, argsSha256=hashlib.sha256(b'[]').hexdigest(),
                assetsSha256=write(asset, dict(pin, ready=True, startedAt='epoch', processId=5,
                                   processStartTicks='100', scope='domestic-static-assets-only')),
                indexesSha256=write(index, dict(ready=True, revision='b'*40, site='gateway-production')))
            self.nodes[name] = dict(Name='/'+name, State=dict(Running=True), Path='/new-api', Args=[],
                Config=dict(Labels={'release.scope': 'cn-refund-gateway'},
                            Env=['OPS_GATEWAY_ID=gateway-production', 'NODE_TYPE=slave']),
                NetworkSettings={'Networks': {net: dict(IPAddress='10.2.0.'+str(i), NetworkID='lab')}})
        self.doc['approvedRefundFleet'] = ','.join(['b'*40+':'+'c'*64]*3)
        self.seal()
        self.answer = b'10.2.0.3 new-api-pricing-reserve\n'
        self.runtime = self.enterContext(patch.object(fleet, '_runtime', return_value=('epoch', 4, 5, '100')))
        self.enterContext(patch.object(cli, 'inspect', side_effect=lambda n: self.nodes[n]))
        self.enterContext(patch.object(cli, 'docker', side_effect=lambda *a: self.answer if 'getent' in a else b'{}'))

    def seal(self):
        self.mark['refundFleetSha256'] = write(self.record, self.doc)
        write(self.marker, self.mark)

    def run_cli(self, *args):
        with patch.object(sys, 'argv', ['cli', '--marker', str(self.marker), *args]):
            cli.main()

    def reject(self, *args):
        with self.assertRaises((ValueError, OSError)):
            self.run_cli(*args)
        self.unchanged()

    def unchanged(self):
        for name in ('hosts', 'weights'):
            self.assertEqual((self.dns / name).read_text(), 'old\n')

    def test_read_only_and_emergency_recovery_without_primaries(self):
        self.run_cli('check-refund')
        self.assertEqual(self.runtime.call_count, 3)
        self.unchanged()
        for role in ('blue', 'green'):
            del self.nodes['cn-'+role]
        self.run_cli('rollback')
        self.assertEqual((self.dns / 'weights').read_text(), 'new-api\n10.2.0.3 100\n')

    def test_downgraded_marker_or_missing_file_stops_both_paths(self):
        old = copy.deepcopy(self.mark)
        old.pop('refundFleetSha256')
        write(self.marker, old)
        self.reject('rollback')
        self.reject('split', '--green-percent', '10')
        self.seal()
        self.record.unlink()
        self.reject('rollback')

    def test_stale_alias_or_multiple_answers(self):
        self.answer += b'10.2.0.5 new-api-pricing-reserve\n'
        self.reject('split', '--green-percent', '0')
        self.answer = b'10.2.0.1 new-api-pricing-reserve\n'
        self.reject('rollback')

    def test_reserve_proposal_requires_exact_source_and_all_four_routes(self):
        alias = 'cn-gateway-bbbbbbbbb-reserve'
        pin = dict(container=alias, revision='b'*40)
        proxy = dict(handler='reverse_proxy', upstreams=[dict(dial=fleet.LEGACY_RESERVE+':3000')])
        checked = dict(proxy, health_checks=dict(active=dict(interval=10_000_000_000)))
        doc = dict(apps=dict(http=dict(servers=dict(domestic=[proxy, checked, checked, proxy]))),
                   unrelated={'dial': 'another:8080'})
        prior = copy.deepcopy(doc)
        with self.assertRaises(ValueError):
            fleet.reserve_proposal(doc, pin)
        digest = hashlib.sha256(json.dumps(doc, sort_keys=True, separators=(',', ':')).encode()).hexdigest()
        with patch.object(fleet, 'RESERVE_BASE', digest):
            proposed = fleet.reserve_proposal(doc, pin)
            self.assertEqual(prior, doc)
            self.assertEqual(fleet._reserve_config(proposed, alias, fleet.LEGACY_RESERVE), prior)
            with self.assertRaises(ValueError):
                fleet.reserve_proposal(doc, dict(pin, revision='c'*40))
        checked['transport'] = {'resolver': {'addresses': ['10.2.0.7:53']}}
        with self.assertRaises(ValueError):
            fleet._reserve_config(doc, fleet.LEGACY_RESERVE, alias)

    def test_outbox_entry_preserves_finance_and_rejects_a_stale_return(self):
        reserve = dict(handler='reverse_proxy', upstreams=[dict(dial='cn-gateway-7266dc24c-reserve:3000')])
        active = dict(active=dict(interval=10_000_000_000))
        hub = dict(handler='reverse_proxy', health_checks=active, stream_close_delay=300_000_000_000,
                   load_balancing=dict(selection_policy=dict(policy='weighted_round_robin', weights=[50, 50])),
                   upstreams=[dict(dial='cn-agency-7266dc24c-state-'+s+':3201') for s in ('blue', 'green')])
        routes = [reserve, dict(reserve, health_checks=active), hub, hub] * 2
        doc = dict(apps=dict(http=dict(servers=dict(gateway=routes))), finance=dict(generation=5))
        prior = copy.deepcopy(doc)
        digest = hashlib.sha256(json.dumps(doc, sort_keys=True, separators=(',', ':')).encode()).hexdigest()
        with patch.object(fleet, 'OUTBOX_BASE', digest):
            plan = fleet.outbox_entry_proposal(doc)
            self.assertEqual(doc, prior)
            self.assertEqual(plan['finance'], prior['finance'])
            pools = plan['apps']['http']['servers']['gateway']
            self.assertEqual(pools[0]['upstreams'][0]['dial'], 'cn-gateway-da1308232-reserve:3000')
            self.assertEqual(pools[2]['upstreams'][1]['dial'], 'cn-agency-da1308232-state-green:3201')
            self.assertEqual(fleet.outbox_entry_proposal(plan, reverse=True), prior)
            latest = json.loads(json.dumps(plan).replace('da1308232', '9a7d999d1'))
            signature = hashlib.sha256(json.dumps(latest, sort_keys=True, separators=(',', ':')).encode()).hexdigest()
            import gateway_retail_registry as registry
            sender = json.loads(json.dumps(plan).replace('da1308232', '74e411d7d'))
            wire = registry._sha(registry._wire(sender))
            with patch.object(fleet, 'SENDER_ENTRY', registry._sha(registry.encode(sender))), \
                    patch.object(registry, 'SOURCE_WIRE', registry._sha(registry._wire(doc))), \
                    patch.object(registry, 'SENDER_WIRE', wire):
                preview = registry.sender_preview(doc, sender, revision=fleet.SENDER)
                self.assertIs(preview['activated'], False)
                self.assertEqual(preview['target'], wire)
                for bad, rev in ((latest, fleet.SENDER), (plan, fleet.SENDER), (sender, fleet.RETAIL),
                                 (dict(sender, finance=dict(generation=6)), fleet.SENDER)):
                    with self.assertRaises(ValueError):
                        registry.sender_preview(doc, bad, revision=rev)
                with patch.object(registry, 'SENDER_WIRE', '0'*64), self.assertRaises(ValueError):
                    registry.sender_preview(doc, sender, revision=fleet.SENDER)
                with self.assertRaises(ValueError):
                    fleet.outbox_entry_proposal(sender, reverse=True, revision=fleet.RETAIL)
            report = json.loads(json.dumps(plan).replace('da1308232', '5c14316c2'))
            with (patch.object(fleet, 'REPORT_ENTRY', registry._sha(registry.encode(report))),
                  patch.object(registry, 'SOURCE_WIRE', registry._sha(registry._wire(doc))),
                  patch.object(registry, 'REPORT_WIRE', registry._sha(registry._wire(report)))):
                self.assertFalse(registry.sender_preview(doc, report, revision=fleet.REPORT)['activated'])
                self.assertEqual(fleet.outbox_entry_proposal(report, reverse=True, revision=fleet.REPORT), prior)
                for bad, rev in ((report, fleet.SENDER), (sender, fleet.REPORT),
                                 (dict(report, finance=dict(generation=6)), fleet.REPORT)):
                    with self.assertRaises(ValueError):
                        registry.sender_preview(doc, bad, revision=rev)
            with patch.object(fleet, 'RETAIL_ENTRY', signature):
                propose = fleet.outbox_entry_proposal
                self.assertEqual(propose(doc, revision=fleet.RETAIL), latest)
                self.assertEqual(propose(latest, reverse=True, revision=fleet.RETAIL), prior)
                for obj, kwargs in ((plan, dict(reverse=True, revision=fleet.RETAIL)),
                                    (latest, dict(reverse=True)), (doc, dict(revision='0'*40)),
                                    (dict(latest, extra=True), dict(reverse=True, revision=fleet.RETAIL))):
                    with self.assertRaises(ValueError):
                        propose(obj, **kwargs)
            with self.assertRaises(ValueError):
                fleet.outbox_entry_proposal(plan)
            for obj, patch_data in [(plan['finance'], {'generation': 6}), (pools[0], reserve),
                                    (pools[2], hub), (pools[6], {'stream_close_delay': 0})]:
                with patch.dict(obj, patch_data), self.assertRaises(ValueError):
                    fleet.outbox_entry_proposal(plan, reverse=True)

    def test_named_fallback_must_not_silently_use_legacy_approval(self):
        active = b'{"dial":"cn-gateway-bbbbbbbbb-reserve:3000"}'
        self.mark['caddyConfigSha256'] = self.doc['caddyConfigSha256'] = hashlib.sha256(active).hexdigest()
        self.seal()
        with patch.object(cli, 'docker', side_effect=lambda *a: self.answer if 'getent' in a else active):
            self.reject('rollback')
            self.reject('split', '--green-percent', '5')

    def test_old_index_cannot_be_reused_even_if_ready(self):
        write(self.root / 'fallback-indexes', dict(ready=True, site='gateway-production', revision='0'*40))
        self.reject('rollback')
        self.reject('split', '--green-percent', '100')

    def test_command_role_requires_proc_and_same_read_only_lock_directory(self):
        proc = self.root / 'proc'
        directory = self.root / 'gateway-background'
        directory.mkdir(mode=0o700)
        (proc / 'root/run').mkdir(parents=True)
        (proc / 'root/run/gateway-background').symlink_to(directory)
        (directory / 'owner').write_text('cn-blue\n')
        lock = directory / 'agency-commands.lock'
        lock.touch()
        node = self.nodes['cn-blue']
        node['Mounts'] = [dict(Destination='/run/gateway-background', Source=str(directory), Type='bind', RW=False)]
        env = node['Config']['Env']
        env.extend(['NODE_NAME=cn-blue', 'GATEWAY_BACKGROUND_OWNER_FILE=/run/gateway-background/owner',
                    'AGENCY_COMMAND_WORKER_MODE=owner'])
        (proc / 'environ').write_bytes('\0'.join(env).encode())
        fleet._command_role('blue', node, proc, directory)
        lock.unlink()
        lock.symlink_to(directory / 'owner')
        with self.assertRaises(ValueError):
            fleet._command_role('blue', node, proc, directory)
        with self.assertRaises(ValueError):
            fleet._command_role('fallback', node, proc, directory)
        env[-1] = 'AGENCY_COMMAND_WORKER_MODE=standby'
        with self.assertRaises(ValueError):
            fleet._command_role('fallback', node, proc, directory)
        (proc / 'environ').write_bytes('\0'.join(env).encode())
        fleet._command_role('fallback', node, proc, directory)
        env.append('AGENCY_COMMAND_WORKER_MODE=owner')
        with self.assertRaises(ValueError):
            fleet._command_role('fallback', node, proc, directory)

    def test_epoch_and_region_are_bound(self):
        self.runtime.return_value = ('epoch', 4, 5, '101')
        self.reject('rollback')
        self.runtime.return_value = ('epoch', 4, 5, '100')
        self.nodes['cn-green']['Config']['Env'][0] = 'OPS_GATEWAY_ID=other'
        self.reject('split', '--green-percent', '1')
        self.run_cli('split', '--green-percent', '0')
        self.assertEqual((self.dns / 'weights').read_text(), 'new-api\n10.2.0.1 100\n')

    def test_mismatched_hub_or_unapproved_standby(self):
        self.doc['slots']['fallback']['revision'] = '7'*40
        self.seal()
        self.reject('rollback')
        self.doc['slots']['fallback'].update(revision='b'*40, readyForTraffic=False)
        self.seal()
        self.reject('split', '--green-percent', '50')

    def test_concurrent_change_keeps_route(self):
        def drift(*args):
            self.marker.write_bytes(self.marker.read_bytes()+b' ')
            return 'epoch', 4, 5, '100'
        self.runtime.side_effect = drift
        self.reject('rollback')


class JointCanary(unittest.TestCase):
    def setUp(self):
        import gateway_joint_canary as joint
        self.joint = joint
        self.root = Path(self.enterContext(tempfile.TemporaryDirectory()))
        self.identity = joint._directory(self.root)
        before = (b'new-api\n10.2.0.1 50\n10.2.0.2 50\n',
                  b'10.2.0.1 new-api\n10.2.0.2 new-api\n10.2.0.2 new-api-green\n10.2.0.3 archive\n')
        for name, data in zip(('weights', 'hosts', 'Corefile'), (*before, b'core')):
            cli.atomic(self.root / name, data.decode())
        self.enterContext(patch.object(joint, 'CORE', hashlib.sha256(b'core').hexdigest()))
        self.states = joint._states(before, ['10.2.0.1', '10.2.0.2'], '10.2.0.4')
        self.snapshot = lambda: joint._snapshot(self.root, self.identity)

    def cycle(self, *, forward=lambda: None, resolve=lambda phase: True, observe=lambda: True):
        self.joint._cycle(self.root, self.identity, self.states, forward, lambda: None, resolve, observe)

    def test_private_retail_retains_original_routes_and_only_reads_certificates(self):
        from copy import deepcopy
        j = self.joint
        original = {'public': True}
        route = {'apps': {'http': {'servers': {'srv0': {'routes': [1]}, 'srv1': {}}},
                          'tls': {'automation': {}}}}
        files = [dict(certificate=f'/certs/{k}.crt', key=f'/certs/{k}.key') for k in range(7)]
        target = deepcopy(route)
        for srv in target['apps']['http']['servers'].values():
            srv['automatic_https'] = {'disable_certificates': True}
        target['apps']['tls'] = dict(certificates=dict(load_files=files),
                                     automation=dict(policies=[dict(disable_ocsp_stapling=True)]))
        edge = dict(Mounts=[dict(Destination=p, Type='bind', RW=False)
                            for f in files for p in f.values()], HostConfig=dict(ReadonlyRootfs=True))
        def proposal(src, *, revision, reverse=False):
            self.assertEqual(revision, fleet.RETAIL)
            self.assertEqual(src, route if reverse else original)
            return deepcopy(original if reverse else route)
        pin = j._sha(json.dumps(target, sort_keys=True, separators=(',', ':')).encode())
        with patch.object(fleet, 'outbox_entry_proposal', side_effect=proposal), patch.object(j, 'RETAIL_PASSIVE', pin):
            j._retail_passive(original, target, edge)
            for change in [route, dict(target, extra=True)]:
                with self.assertRaises(ValueError):
                    j._retail_passive(original, change, edge)
            edge['Mounts'][0]['RW'] = True
            with self.assertRaises(ValueError):
                j._retail_passive(original, target, edge)
            edge['Mounts'].pop(0)
            with self.assertRaises(ValueError):
                j._retail_passive(original, target, edge)

    def test_new_price_requires_matching_assets_and_index_tool(self):
        mod = self.joint
        a, i = self.root / 'assets', self.root / 'indexes'
        prep = dict(assetsReceipt=str(a), indexesReceipt=str(i))
        assets = dict(manifest=mod.RETAIL_ASSETS, files=261, entries=6)
        index = dict(toolSha256=mod.RETAIL_INDEX)
        pin = dict(manifest=mod.RETAIL_ASSETS, assetsSha256=write(a, assets), indexesSha256=write(i, index))
        mod._retail_receipts(pin, prep)
        for drift in [dict(files=255), dict(entries=5), dict(manifest='b'*64)]:
            receipt = write(a, dict(assets, **drift))
            with self.assertRaises(ValueError):
                mod._retail_receipts(dict(pin, assetsSha256=receipt), prep)
        write(a, assets)
        wrong = write(i, dict(toolSha256='0'*64))
        with self.assertRaises(ValueError):
            mod._retail_receipts(dict(pin, indexesSha256=wrong), prep)

    def test_loss_of_candidate_does_not_prevent_rollback(self):
        def observe():
            self.assertIn(b'10.2.0.4 new-api\n', self.snapshot()[1])
            raise TimeoutError('candidate lost')

        phases = []
        with self.assertRaises(TimeoutError):
            self.cycle(resolve=lambda name: not phases.append((name, self.snapshot())), observe=observe)
        self.assertEqual(self.snapshot(), self.states[0])
        self.assertEqual(phases[-2:], [('withdraw', self.states[1]), ('restored', self.states[0])])

    def test_lost_rename_receipt_at_each_boundary(self):
        atomic = cli.atomic
        for lost in range(1, 5):
            writes = []

            def write_once(path, text):
                atomic(path, text)
                writes.append(path.name)
                if len(writes) == lost:
                    raise OSError('rename acknowledgement lost')

            with self.subTest(lost=lost), patch.object(cli, 'atomic', side_effect=write_once):
                if lost <= 2:
                    with self.assertRaises(OSError):
                        self.cycle()
                else:
                    self.cycle()
                self.assertEqual(self.snapshot(), self.states[0])

    def test_drift_not_clobbered_and_return_can_resume_after_recovery(self):
        def drift():
            cli.atomic(self.root / 'hosts', 'external change\n')
            return True

        with self.assertRaisesRegex(ValueError, 'foreign'):
            self.cycle(observe=drift)
        self.assertEqual(self.snapshot()[1], b'external change\n')
        cli.atomic(self.root / 'hosts', self.states[2][1].decode())
        with self.assertRaisesRegex(ValueError, 'not confirmed'):
            self.joint._restore(self.root, self.identity, self.states, lambda: None, lambda phase: False)
        self.assertEqual(self.snapshot(), self.states[1])
        self.joint._restore(self.root, self.identity, self.states, lambda: None, lambda phase: True)
        self.assertEqual(self.snapshot(), self.states[0])

    def test_cannot_expose_a_candidate_if_second_gate_fails(self):
        checks = iter((True, False))
        with self.assertRaisesRegex(ValueError, 'not ready'):
            self.cycle(forward=lambda: self.joint._check(next(checks), 'not ready'),
                       observe=lambda: self.fail('unapproved selection'))
        self.assertEqual(self.snapshot(), self.states[0])

    def test_joint_exercise_requires_two_enrollments_and_consumes_one_grant(self):
        import time
        joint = self.joint
        path = self.root / 'domestic-dns-canary.json'
        before = self.states[0]
        baseline = ('a'*64, joint._sha(before[0]), joint._sha(before[1]))
        grant = dict(scope='cn-http-5-percent-return', baseline=list(baseline), site='gateway-production',
                     issuedAt=int(time.time()), writerGeneration=5, backgroundTransfer=False, d1=False,
                     recovery=False, weights=before[0].decode(), hosts=before[1].decode(),
                     candidateAddress='10.2.0.4', candidateMarker='b'*64)
        digest = write(path, grant)

        def group(offset):
            pins = {role: dict(address='10.2.0.'+str(i), container=str(i), containerId=str(i)*64)
                    for i, role in enumerate(fleet.SLOTS, offset)}
            return dict(slots=pins, site=grant['site'], network='domestic', refundFix=fleet.FIX,
                        dnsConfig=str(self.root) if offset == 1 else '/isolated', dnsId=offset, caddyId=offset)

        old, new = group(1), group(4)
        self.enterContext(patch.object(joint, 'BASELINE', baseline))
        self.enterContext(patch.object(joint, '_locks'))
        self.enterContext(patch.object(joint, '_enrolled', side_effect=lambda p, d, i: (old, new)[i]))
        args = dict(handles=[], guard=lambda a, b: True, resolve=lambda phase: True,
                    observe=lambda: self.snapshot() == self.states[2])
        joint.exercise(path, digest, **args)
        with self.assertRaises(FileExistsError):
            joint.exercise(path, digest, **args)
        for rev, expected in ((fleet.RETAIL, 2), ('0'*40, None)):
            parent = self.root / rev
            parent.mkdir()
            request = parent / path.name
            pin = write(request, dict(grant, candidateRevision=rev))
            if expected is None:
                with self.assertRaisesRegex(ValueError, 'unapproved candidate'):
                    joint.exercise(request, pin, **args)
            else:
                with patch.object(joint, '_enrolled', side_effect=lambda p, d, i: old if not i else new) as lookup:
                    joint.exercise(request, pin, **args)
                    self.assertEqual([c.args[-1] for c in lookup.call_args_list if c.args[-1]], [2, 2])
            self.assertEqual(self.snapshot(), before)
        other = self.root / 'other'
        other.mkdir()
        other_path = other / path.name
        write(other_path, grant)
        new['slots']['green']['containerId'] = old['slots']['fallback']['containerId']
        with self.assertRaisesRegex(ValueError, 'overlapping'):
            joint.exercise(other_path, digest, **args)
        self.assertEqual(self.snapshot(), before)

    def test_open_handle_without_kernel_lock_is_not_authority(self):
        import fcntl
        paths = [self.root / str(i) for i in range(5)]
        files = [self.enterContext(p.open('w')) for p in paths]
        for handle in files:
            fcntl.flock(handle, fcntl.LOCK_EX | fcntl.LOCK_NB)
        with patch.object(self.joint, 'LOCKS', paths):
            self.joint._locks(files)
            fcntl.flock(files[2], fcntl.LOCK_UN)
            with self.assertRaisesRegex(ValueError, 'lost release lock'):
                self.joint._locks(files)
