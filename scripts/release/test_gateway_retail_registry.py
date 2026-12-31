import fcntl
import tempfile
from pathlib import Path
from unittest.mock import patch
import unittest
from copy import deepcopy

import gateway_retail_registry as registry
import gateway_private_dns as dns
import gateway_refund_fleet as fleet


class TestRegistry(unittest.TestCase):
    def setUp(self):
        prior = fleet.OUTBOX_PAIR[0]
        self.old = dict(mode='private-dns', revision=prior, caddy='original', dns='resolver',
                        caddyId='a'*64, caddyConfigSha256=registry.SOURCE_WIRE,
                        commissionAdmissionEnabled=False, agencyCommissionAdmissionEnabled=False,
                        agencyWorker='stale', ordinaryScannerOwner='stale', workerRevision='unchanged')
        self.trial = dict(mode='private-dns', prepared={}, caddy='disposable', dns='temporary')
        self.groups = []
        for i, (m, rev, binary) in enumerate([(self.old, prior, registry.canary.BINARIES[0]),
                                              (self.trial, fleet.RETAIL, registry.canary.RETAIL_BINARY)]):
            record = dict(slots={}, site='gateway-production', network='new-api-seedance_edge',
                          caddyId='ab'[i]*64, dnsConfig=m['dns'], dnsId='cd'[i]*64,
                          refundFix=fleet.FIX, corefileSha256=registry.canary.CORE,
                          approvedRefundFleet=','.join([rev+':'+binary]*3))
            for n, role in enumerate(fleet.SLOTS):
                m[role] = 'cn-gateway-' + rev[:9] + '-' + ('reserve' if n == 2 else role)
                pin = dict(container=m[role], imageId='sha256:'+str(i)*64, containerId=str(3*i+n)*64,
                           address=f'172.26.{i}.{n+2}', binarySha256=binary, revision=rev, readyForTraffic=True)
                record['slots'][role] = pin
                info = dict(container=pin['container'], containerId=pin['containerId'], imageId=pin['imageId'])
                m.setdefault('prepared', {})[role] = info
                if i == 0:
                    m['prepared'+role.title()] = info
            record['reserveRoute'] = m['fallback']
            self.groups.append(record)
        self.hubs = [dict(container='cn-agency-9a7d999d1-state-'+color, imageId=registry.HUB_IMAGE,
                          containerId=str(n+7)*64) for n, color in enumerate(['blue', 'green'])]

    def build(self):
        return registry._rebind(self.old, self.groups[0], self.trial, self.groups[1], prepared=self.hubs)

    def test_retains_original_edge_and_all_prior_evidence(self):
        baseline = deepcopy([self.old, self.trial, self.groups])
        record, fleet_doc = self.build()
        self.assertEqual([self.old, self.trial, self.groups], baseline)
        self.assertEqual((record['caddy'], record['dns']), ('original', 'resolver'))
        self.assertEqual(record['caddyId'], fleet_doc['caddyId'])
        self.assertEqual(fleet_doc['dnsId'], self.groups[0]['dnsId'])
        self.assertEqual(record['workerRevision'], 'unchanged')
        self.assertEqual(record['agencyWorker'], 'cn-agency-7266dc24c-worker')
        self.assertEqual(record['ordinaryScannerOwner'], 'cn-scan-9a7d999d1-blue')
        self.assertFalse(record['commissionAdmissionEnabled'])
        self.assertFalse(record['agencyCommissionAdmissionEnabled'])
        for role in fleet.SLOTS:
            self.assertEqual(dns.preparation(record, role)['containerId'], fleet_doc['slots'][role]['containerId'])
            self.assertEqual(record['prepared'][role], record['prepared'+role.title()])

    def test_crossed_sources_are_refused(self):
        for kind in ['trial', 'overlap', 'worker', 'reader', 'prepared', 'finance', 'asset', 'standby']:
            self.setUp()
            if kind == 'trial': self.groups[1]['dnsId'] = self.groups[0]['dnsId']
            if kind == 'overlap': self.groups[1]['slots']['blue']['address'] = '172.26.0.2'
            if kind == 'worker': self.hubs[0]['containerId'] = registry.HUB_WORKER
            if kind == 'reader': self.hubs.reverse()
            if kind == 'prepared': self.trial['preparedBlue'] = self.old['preparedBlue']
            if kind == 'finance': self.old['agencyCommissionAdmissionEnabled'] = True
            if kind == 'asset': self.groups[1]['slots']['green']['binarySha256'] = 'f'*64
            if kind == 'standby': self.groups[1]['reserveRoute'] = self.old['fallback']
            with self.subTest(kind=kind), self.assertRaises(ValueError):
                self.build()

    def test_runtime_hash_is_not_cold_hash(self):
        self.assertEqual(registry._wire({'b': '<&>', 'a': 1}), b'{"a":1,"b":"\\u003c\\u0026\\u003e"}')

class Recovery(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory(dir='/dev/shm')
        self.addCleanup(tmp.cleanup)
        root = Path(tmp.name)
        self.marker, self.fleet = root/'gateway-routing-mode.json', root/fleet.RECORD
        prior = TestRegistry()
        prior.setUp()
        group = prior.groups[0]
        group['caddyConfigSha256'] = registry.SOURCE_WIRE
        fields = ('assetsSha256', 'indexesSha256', 'argsSha256', 'manifest')
        for item in group['slots'].values():
            item.update(dict.fromkeys(fields, 'b'*64))
        prior.old.update(snapshotSite=group['site'], network=group['network'], dnsConfig=group['dnsConfig'],
                         refundFleetSha256=registry._sha(registry.encode(group)))
        self.source = (registry.encode(prior.old), registry.encode(group))
        self.marker.write_bytes(registry.encode({'reviewed': 'next-marker'}))
        self.fleet.write_bytes(registry.encode({'reviewed': 'next-fleet'}))
        self.marker.chmod(0o644)
        self.fleet.chmod(0o600)
        self.next = tuple(registry._sha(p.read_bytes()) for p in (self.marker, self.fleet))
        self.handles = []
        for i in range(5):
            handle = (root/str(i)).open('xb')
            self.addCleanup(handle.close)
            fcntl.flock(handle, fcntl.LOCK_EX | fcntl.LOCK_NB)
            self.handles.append(handle)
        self.enterContext(patch.multiple(registry.canary, MARKER=self.marker,
                          LOCKS=tuple(Path(v.name) for v in self.handles), BASELINE=(registry._sha(self.source[0]),)))
        self.enterContext(patch.object(registry, 'SOURCE_FLEET', registry._sha(self.source[1])))

    def restore(self, verify=lambda:True):
        return registry.recover_registration(self.source, reviewed=self.next, handles=self.handles,
                                             guard=lambda:None, verify_original=verify)

    def test_recover_after_first_rename_and_lost_receipt(self):
        with patch.object(registry.stages, '_sync', side_effect=OSError('interrupted')):
            with self.assertRaises(OSError):
                self.restore()
        self.assertEqual(self.marker.read_bytes(), self.source[0])
        self.assertEqual(registry._sha(self.fleet.read_bytes()), self.next[1])
        self.assertEqual(self.restore(), self.restore())
        self.assertEqual((self.marker.read_bytes(), self.fleet.read_bytes()), self.source)
        self.assertEqual([p.stat().st_mode & 0o777 for p in (self.marker, self.fleet)], [0o644, 0o600])

    def test_drift_wrong_direction_or_live_writer_blocks_restore(self):
        with self.assertRaises(ValueError):
            self.restore(lambda:False)
        for raw in (b'unknown', self.source[1]):
            self.fleet.write_bytes(raw)
            with self.assertRaises(ValueError):
                self.restore()
            self.assertEqual(self.next[0], registry._sha(self.marker.read_bytes()))
            self.assertEqual(self.fleet.read_bytes(), raw)

    def test_lost_lock_before_replace(self):
        def release():
            fcntl.flock(self.handles[0], fcntl.LOCK_UN)
            return True
        with self.assertRaises(ValueError):
            self.restore(release)
        self.assertEqual(tuple(registry._sha(p.read_bytes()) for p in (self.marker, self.fleet)), self.next)

    def forward_fixture(self):
        self.restore()
        fixture = TestRegistry()
        fixture.setUp()
        source = registry.fleet.read_record(self.marker, registry.canary.BASELINE[0])
        self.evidence = dict(at='then', controller='fixed', caddyStartupRecoveryReceipt='startup',
                             agencyStateReceipt='reader', agencyWorkerReceipt='original',
                             lifecycleReceipt='phase', backup={'active': True},
                             primaryHandoff={'active': True}, reserveTransition={'active': True})
        source.update(self.evidence)
        self.source = (registry.encode(source), self.source[1])
        self.marker.write_bytes(self.source[0])
        self.enterContext(patch.object(registry.canary, 'BASELINE', (registry._sha(self.source[0]),)))
        draft, group = fixture.build()
        draft.pop('refundFleetSha256')
        for item in group['slots'].values():
            item.update(dict.fromkeys(('assetsSha256', 'indexesSha256', 'argsSha256', 'manifest'), 'c'*64))
        draft.update(snapshotSite=group['site'], network=group['network'], dnsConfig=group['dnsConfig'])
        backup = {k: group['slots']['fallback'][k] for k in ('revision', 'container', 'containerId', 'imageId')}
        self.evidence.update(at='now', caddyStartupRecoveryReceipt='startup2', agencyStateReceipt='reader2',
                             lifecycleReceipt='phase2', backup=dict(backup, receipt='accepted'),
                             primaryHandoff={'proof': 'next'}, reserveTransition={'proof': 'next'})
        new = dict(draft, **self.evidence, refundFleetSha256=registry._sha(registry.encode(group)))
        self.new = registry.encode(new), registry.encode(group)
        self.next = tuple(map(registry._sha, self.new))
        self.enterContext(patch.object(registry, 'preview', return_value=(draft, group)))

    def install(self, verify=None):
        return registry.register_verified(original={}, proposal={}, prepared=[], inspect=None,
            guard=lambda:None, handles=self.handles, lifecycle=self.evidence, reviewed=self.next,
            verify_target=verify or (lambda *raw: raw == self.new))

    def test_forward_and_reverse_persist_in_order(self):
        self.forward_fixture()
        self.assertEqual(self.install(), self.next)
        self.assertEqual((self.marker.read_bytes(), self.fleet.read_bytes()), self.new)
        self.assertEqual([p.stat().st_mode & 0o777 for p in (self.marker, self.fleet)], [0o644, 0o600])
        self.restore()
        self.assertEqual((self.marker.read_bytes(), self.fleet.read_bytes()), self.source)

    def test_forward_interruption_and_loss_of_target_do_not_publish_marker(self):
        self.forward_fixture()
        with patch.object(registry.stages, '_sync', side_effect=OSError('crash')):
            with self.assertRaises(OSError):
                self.install()
        self.assertEqual((self.marker.read_bytes(), self.fleet.read_bytes()), (self.source[0], self.new[1]))
        with self.assertRaises(ValueError):
            self.install()
        self.restore()
        with self.assertRaises(ValueError):
            self.install(lambda *_: self.fleet.read_bytes() == self.source[1])
        self.assertEqual(self.marker.read_bytes(), self.source[0])
        self.restore()
        self.assertEqual(self.fleet.read_bytes(), self.source[1])

    def test_no_install_with_stale_receipts_or_changed_writer(self):
        self.forward_fixture()
        for field, invalid in [('agencyStateReceipt', 'reader'), ('agencyWorkerReceipt', 'new'),
                               ('backup', dict(self.evidence['backup'], revision=fleet.OUTBOX_PAIR[0])),
                               ('finance', True), ('controller', 'other')]:
            with patch.dict(self.evidence, {field: invalid}), self.assertRaises(ValueError):
                self.install(lambda *_: True)
        with self.assertRaises(ValueError):
            self.install(lambda *_: False)
        self.assertEqual((self.marker.read_bytes(), self.fleet.read_bytes()), self.source)

    def test_lost_lock_cannot_publish_after_verified_callback(self):
        self.forward_fixture()
        def lost(*_):
            fcntl.flock(self.handles[-1], fcntl.LOCK_UN)
            return True
        with self.assertRaises(ValueError):
            self.install(lost)
        self.assertEqual((self.marker.read_bytes(), self.fleet.read_bytes()), self.source)
