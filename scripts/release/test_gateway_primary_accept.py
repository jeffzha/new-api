import json
from pathlib import Path
import tempfile
import time
import unittest
from unittest.mock import patch

import gateway_primary_accept as a


class Acceptance(unittest.TestCase):
    def setUp(self):
        j = a.j
        self.root = Path(self.enterContext(tempfile.TemporaryDirectory()))
        self.path = self.root/'domestic-primary-stages.json'
        self.old = ['10.0.0.2', '10.0.0.3']
        self.new = ['10.0.0.5', '10.0.0.6']
        self.original = (b'new-api\n10.0.0.2 50\n10.0.0.3 50\n',
                         b'10.0.0.2 new-api\n10.0.0.3 new-api\n10.0.0.3 new-api-green\n')
        for f, v in zip(('weights', 'hosts', 'Corefile'), [*self.original, b'core']):
            (self.root/f).write_bytes(v)
        self.enterContext(patch.object(j, 'CORE', j._sha(b'core')))
        self.enterContext(patch.object(j, 'BASELINE', ('a'*64, *map(j._sha, self.original))))
        self.enterContext(patch.object(j, '_locks'))

        def fleet(path, digest, i):
            values = self.old+['10.0.0.4'] if i == 0 else self.new+['10.0.0.7']
            return dict(site='gateway-production', network='edge', refundFix='same', dnsId=i, caddyId=i,
                        dnsConfig=str(self.root) if not i else 'other',
                        slots={role: dict(container=ip, containerId=ip, address=ip)
                               for role, ip in zip(j.fleet.SLOTS, values)})
        self.enterContext(patch.object(j, '_enrolled', side_effect=fleet))
        now = int(time.time())
        issued = now-35
        self.grant = dict(site='gateway-production', scope=a.stages.SCOPE, baseline=list(j.BASELINE),
                          writerGeneration=5, candidateRevision=j.fleet.RETAIL, candidateMarker='b'*64,
                          weights=self.original[0].decode(), hosts=self.original[1].decode(), issuedAt=issued,
                          backgroundTransfer=False, recovery=False, reload=False, d1=False, retainPrimary=True,
                          entry=j.fleet.OUTBOX_BASE, review='c'*64, shares=a.stages.SHARES, candidateAddresses=self.new)
        raw = json.dumps(self.grant).encode()
        self.path.write_bytes(raw)
        self.digest = j._sha(raw)
        self.proof = dict(original=j.BASELINE[0], candidate='b'*64, revision=j.fleet.RETAIL, entry=j.fleet.OUTBOX_BASE,
                          scope='gateway-production', tenant='tenant_37d7eee224105e97', writer=5,
                          background='cn-gateway-7266dc24c-blue', scanner='cn-gateway-7266dc24c-blue',
                          oldRecovery=True, newRecovery=True, originalReserveAndHub=True, oldBridgeOwners=True,
                          scannerFenced=True, noNewFinancialAuthority=True, sameListener=True, streamsIntact=True,
                          externalBoth=True, privateBoth=True, healthy=True, returnTested=True,
                          model=dict(blue=[2, 1, 0, 0, 0, 0], green=[1, 1, 0, 0, 0, 0]),
                          selectedMs=(now-30)*1000, observedMs=now*1000,
                          priorReceipt=[101, 'gw-99-100', 2, (now-36)*1000],
                          freshReceipt=[105, 'gw-102-104', 2, (now-5)*1000])

    def start(self):
        ok = lambda *args: True
        return a.stages.run(self.path, self.digest, handles=(), resolve=ok, rollback_ready=ok,
                            guard=ok, observe=ok, accept=lambda d, state: a.accept(
                                self.path, d, state, handles=(), observe=lambda *args: self.proof))

    def test_promote_and_recover_from_persisted_files(self):
        self.assertTrue(self.start())
        self.assertEqual(self.path.with_suffix('.accepted').read_text(), self.digest)
        self.assertTrue(self.path.with_suffix('.primary-proof.json').is_file())
        a.stages.recover(self.path, self.digest, handles=(), resolve=lambda *a: True, rollback_ready=lambda *a: True)
        self.assertEqual(self.path.with_suffix('.returned').read_text(), self.digest)
        self.assertEqual([(self.root/k).read_bytes() for k in ('weights', 'hosts')], list(self.original))

    def test_healthy_probes_only_restore_original_dns(self):
        self.proof['model'] = {}
        with self.assertRaisesRegex(ValueError, 'model traffic'):
            self.start()
        self.assertFalse(self.path.with_suffix('.accepted').exists())
        self.assertEqual([(self.root/k).read_bytes() for k in ('weights', 'hosts')], list(self.original))

    def test_unreconciled_receipt_duplicate_or_missing_stream(self):
        for bad in [dict(freshReceipt=self.proof['priorReceipt']), dict(freshReceipt=[102,'gw-102-104',1,0]),
                    dict(newRecovery=False), dict(writer=6), dict(tenant='other'), dict(scope='other'),
                    dict(unknown='extra'), dict(oldBridgeOwners=False), dict(privateBoth=False), dict(scannerFenced=False)]:
            with self.subTest(bad=bad), self.assertRaises(ValueError):
                a._check({**self.proof, **bad}, self.grant, int(time.time()*1000))
        for bad in ([2, 0, 0, 0, 0, 0], [1, 1, 0, 0, 1, 0], [1, 1, 0, 0, 0, 1], [1, 1, 1, 0, 0, 0]):
            with self.assertRaises(ValueError):
                a._model_counts({**self.proof['model'], 'green': bad})
