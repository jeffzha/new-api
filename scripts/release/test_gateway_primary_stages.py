import hashlib
import json
from pathlib import Path
import tempfile
import time
import unittest
from unittest.mock import patch

import gateway_primary_stages as stage


class Stages(unittest.TestCase):
    def setUp(self):
        j = stage.j
        self.folder = Path(self.enterContext(tempfile.TemporaryDirectory()))
        self.identity = j._directory(self.folder)
        self.before = (b'new-api\n10.0.1.1 50\n10.0.1.2 50\n',
                       b'10.0.1.1 new-api\n10.0.1.2 new-api\n10.0.1.2 new-api-green\n10.0.1.9 archive\n')
        self.old = ['10.0.1.1', '10.0.1.2']
        self.new = ['10.0.1.3', '10.0.1.4']
        self.states = stage._states(self.before, self.old, self.new)
        self.enterContext(patch.object(j, 'CORE', j._sha(b'core')))
        j.dns.atomic(self.folder / 'Corefile', 'core')
        self.reset(self.before)
        self.ok = lambda *a: True
        self.args = self.folder, self.identity, self.states

    def reset(self, values):
        for name, contents in zip(('weights', 'hosts'), values):
            stage.j.dns.atomic(self.folder / name, contents.decode())

    def read(self):
        return stage.j._snapshot(self.folder, self.identity)

    def test_return_after_lost_rename_at_each_step(self):
        original = stage.j.dns.atomic
        for fail in range(1, 10):
            count = 0

            def crash(*args):
                nonlocal count
                original(*args)
                count += 1
                if count == fail:
                    raise OSError('lost completion')

            with self.subTest(fail=fail), patch.object(stage.j.dns, 'atomic', crash):
                with self.assertRaises(OSError):
                    stage._advance(*self.args, self.ok, self.ok, self.ok, self.ok, None)
                stage._return(*self.args, self.ok, self.ok)
                self.assertEqual(self.read(), self.before)

    def test_gate_failure_keeps_old_alternate_and_no_next_step(self):
        for n in range(1, 7):
            calls = []

            def guard(step):
                calls.append(step)
                if step == n:
                    raise RuntimeError('monitor')

            with self.assertRaises(RuntimeError):
                stage._advance(*self.args, guard, self.ok, self.ok, self.ok, None)
            self.assertEqual(calls, list(range(1, n+1)))
            self.assertEqual(self.before, self.read())

    def test_observation_loss_at_each_stage(self):
        for n in range(1, 7):
            with self.assertRaisesRegex(ValueError, 'public evidence'):
                stage._advance(*self.args, self.ok, self.ok, lambda k, _: k != n, self.ok, None)
            self.assertEqual(self.read(), self.before)

    def test_foreign_file_not_overwritten(self):
        for pair in ((b'other', self.before[1]), (self.states[-1][0], self.before[1])):
            self.reset(pair)
            with self.assertRaisesRegex(ValueError, 'foreign'):
                stage._return(*self.args, self.ok, self.ok)
            self.assertEqual(pair, self.read())

    def test_resume_requires_resolver_and_owner(self):
        self.reset(self.states[-1])
        with self.assertRaisesRegex(ValueError, 'weights uncertain'):
            stage._return(*self.args, self.ok, lambda *_: False)
        self.assertEqual(self.read(), self.states[-2])
        with self.assertRaisesRegex(ValueError, 'weights uncertain'):
            stage._return(*self.args, self.ok, lambda *_: False)
        with self.assertRaises(RuntimeError):
            stage._return(*self.args, lambda: self.fail_owner(), self.ok)
        self.assertEqual(self.read(), self.states[-2])
        stage._return(*self.args, self.ok, self.ok)
        self.assertEqual(self.read(), self.before)

    @staticmethod
    def fail_owner():
        raise RuntimeError('lost owner')

    def test_grant_bound_to_this_pair_one_use_only(self):
        j = stage.j
        path = self.folder / 'domestic-primary-stages.json'
        grant = dict(baseline=['f'*64, *map(j._sha, self.before)], scope=stage.SCOPE,
                     site='gateway-production', writerGeneration=5, candidateRevision=j.fleet.RETAIL,
                     entry=j.fleet.OUTBOX_BASE, shares=list(stage.SHARES), backgroundTransfer=False,
                     d1=False, recovery=False, reload=False, candidateMarker='b'*64, review='d'*64,
                     issuedAt=int(time.time()), retainPrimary=True, candidateAddresses=self.new,
                     weights=self.before[0].decode(), hosts=self.before[1].decode())
        self.enterContext(patch.object(j, 'BASELINE', tuple(grant['baseline'])))
        self.enterContext(patch.object(j, '_locks'))

        def group(group_id, ips):
            slots = {role: dict(container=ip, containerId=ip, address=ip)
                     for role, ip in zip(j.fleet.SLOTS, ips)}
            return dict(slots=slots, network='edge', site=grant['site'], refundFix=j.fleet.FIX,
                        dnsConfig=str(self.folder / group_id), dnsId=group_id, caddyId=group_id)

        old = group('', self.old+['10.0.1.5'])
        new = group('peer', self.new+['10.0.1.6'])
        enrolled = self.enterContext(patch.object(j, '_enrolled', side_effect=lambda p, d, i: {0: old, 2: new}[i]))
        checks = dict(handles=(), resolve=self.ok, rollback_ready=self.ok)

        def seal(**changes):
            raw = json.dumps(dict(grant, **changes)).encode()
            path.write_bytes(raw)
            return hashlib.sha256(raw).hexdigest()

        for changes in [dict(scope='cn-http-5-percent-return'), dict(writerGeneration=6), dict(d1=True),
                        dict(backgroundTransfer=True), dict(candidateRevision=j.fleet.OUTBOX_PAIR[1]),
                        dict(candidateAddresses=self.old), dict(issuedAt=1), dict(retainPrimary=False)]:
            with self.assertRaises(ValueError):
                stage.run(path, seal(**changes), **checks, guard=self.ok, observe=self.ok, accept=self.ok)
            self.assertFalse(path.with_suffix('.started').exists())
        digest = seal()
        self.assertTrue(stage.run(path, digest, **checks, guard=self.ok, observe=self.ok, accept=self.ok))
        self.assertEqual(self.read(), self.states[-1])
        self.assertEqual(self.read()[1], b'10.0.1.3 new-api\n10.0.1.4 new-api\n10.0.1.4 new-api-green\n10.0.1.9 archive\n')
        enrolled.side_effect = lambda p, d, i: {0: old}[i]
        with self.assertRaises(ValueError):
            stage.recover(path, digest, handles=(), resolve=self.ok, rollback_ready=lambda *_: False)
        self.assertEqual(self.read(), self.states[-1])
        stage.recover(path, digest, **checks)
        self.assertEqual(self.read(), self.before)
        with self.assertRaises(ValueError):
            stage.run(path, digest, **checks, guard=self.ok, observe=self.ok, accept=self.ok)

    def test_failed_accept_rolls_back(self):
        with self.assertRaisesRegex(ValueError, 'acceptance'):
            stage._advance(*self.args, self.ok, self.ok, self.ok, self.ok, lambda *_: False)
        self.assertEqual(self.read(), self.before)
