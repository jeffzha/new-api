import hashlib
import json
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import patch

import tier_recovery as recovery


class TierProducerReview(unittest.TestCase):
    def test_outbox_pair_rejects_mixed_or_unreviewed_inputs(self):
        with tempfile.TemporaryDirectory() as root:
            repo = Path(root)

            def git(*args):
                return subprocess.check_output(['git', '-c', 'user.name=Fixture', '-c',
                                                'user.email=test@example.invalid', *args], cwd=repo).decode().strip()

            git('init', '-q')
            file = repo / 'producer.go'
            file.write_bytes(b'old')
            git('add', 'producer.go')
            git('commit', '-qm', 'old')
            old = git('rev-parse', 'HEAD')
            file.write_bytes(b'new')
            git('commit', '-qam', 'paired')
            new = git('rev-parse', 'HEAD')
            git('commit', '--allow-empty', '-qm', 'unreviewed descendant')
            child = git('rev-parse', 'HEAD')
            previous = {file.name: git('rev-parse', old + ':producer.go')}
            current = {file.name: git('rev-parse', new + ':producer.go')}
            artifacts = {}
            for name in ('new-api', 'agency-hub', 'agency-price-bridge', 'agency-queue-indexes'):
                (repo / name).write_bytes(name.encode())
                artifacts[name] = hashlib.sha256(name.encode()).hexdigest()
            review = repo / 'review.json'
            review.write_text(json.dumps(dict(schema='domestic-finance-paired28-independent-v1',
                              commit=new, tree=git('rev-parse', new + '^{tree}'), base=old, fixAncestor=old,
                              site=dict(tenant='tenant_37d7eee224105e97', gateway='gateway-production'),
                              previousSources=previous, sources=current, artifacts=artifacts)))
            args = dict(pricing_hub=repo / 'agency-hub', outbox_bridge=repo / 'agency-price-bridge',
                        outbox_indexes=repo / 'agency-queue-indexes', outbox_review=review,
                        outbox_scope='tenant_37d7eee224105e97/gateway-production')
            slot = (new, repo / 'new-api', artifacts['new-api'])
            slots = dict.fromkeys(recovery.ROLES, slot)
            with patch.multiple(recovery, FIX=old, PRICING=old, PRICING_SOURCES=previous, OUTBOX=new,
                                OUTBOX_REVIEW=hashlib.sha256(review.read_bytes()).hexdigest()):
                flags = recovery.refund_fleet_ldflag(repo, slots, **args)
                self.assertEqual(flags, '-X main.approvedRefundFleet=' + ','.join([new + ':' + slot[2]] * 3))
                for role in recovery.ROLES:
                    for bad in ((old, *slot[1:]), (new, file, slot[2]), (new, slot[1], '0' * 64)):
                        with self.subTest(role=role, bad=bad), self.assertRaises(ValueError):
                            recovery.refund_fleet_ldflag(repo, {**slots, role: bad}, **args)
                for revision in (child, old):
                    with self.assertRaises(ValueError):
                        recovery.refund_fleet_ldflag(repo, dict.fromkeys(slots, (revision, *slot[1:])), **args)
                for key in args:
                    for bad in (None, 'other/gateway-production' if key == 'outbox_scope' else file):
                        with self.subTest(key=key, bad=bad), self.assertRaises(ValueError):
                            recovery.refund_fleet_ldflag(repo, slots, **{**args, key: bad})
                review.write_bytes(review.read_bytes() + b' ')
                with self.assertRaises(ValueError):
                    recovery.refund_fleet_ldflag(repo, slots, **args)

    def test_review_is_scoped_to_one_commit_and_one_artifact(self):
        with tempfile.TemporaryDirectory() as root:
            repo = Path(root)

            def git(*args):
                return subprocess.check_output(['git', '-c', 'user.name=Fixture', '-c',
                                                'user.email=test@example.invalid', *args], cwd=repo).decode().strip()

            def commit(path, data):
                path.parent.mkdir(parents=True, exist_ok=True)
                path.write_bytes(data)
                git('add', '--', path.relative_to(repo).as_posix())
                git('commit', '-qm', 'fixture')
                return git('rev-parse', 'HEAD')

            git('init', '-q')
            source = repo / 'service' / 'agency_gateway.go'
            fix = commit(source, b'locked refund')
            replay = commit(source, b'locked refund and paid replay')
            child = commit(repo / 'notes', b'another commit')
            contract = commit(repo / 'pkg' / 'agencycontract' / 'tier.go', b'different contract')
            binary = repo / 'new-api'
            binary.write_bytes(b'reviewed')
            reviewed = hashlib.sha256(binary.read_bytes()).hexdigest()

            hub = repo / 'agency-hub'
            hub.write_bytes(b'paired consumer')
            sources = {name: git('rev-parse', contract + ':' + name)
                       for name in ('service/agency_gateway.go', 'pkg/agencycontract')}
            later = commit(repo / 'notes', b'after pricing')
            slots = {role: (contract, binary, reviewed) for role in recovery.ROLES}
            with patch.multiple(recovery, FIX=fix, PRICING=contract, PRICING_BINARY=reviewed,
                                PRICING_SOURCES=sources, PRICING_HUB=hashlib.sha256(hub.read_bytes()).hexdigest()):
                flags = recovery.refund_fleet_ldflag(repo, slots, pricing_hub=hub)
                self.assertEqual(flags.count(contract + ':' + reviewed), 3)
                with self.assertRaises(ValueError):
                    recovery.refund_fleet_ldflag(repo, slots)
                with self.assertRaises(ValueError):
                    recovery.refund_fleet_ldflag(repo, dict(slots, standby=(fix, binary, reviewed)), pricing_hub=hub)
                with self.assertRaises(ValueError):
                    recovery.refund_fleet_ldflag(repo, dict(slots, green=(contract, binary, '0' * 64)), pricing_hub=hub)
                with self.assertRaises(subprocess.CalledProcessError):
                    recovery.refund_fleet_ldflag(repo, {k: (later, binary, reviewed) for k in slots})
                with patch.dict(sources, {'pkg/agencycontract': 'f' * 40}), self.assertRaises(ValueError):
                    recovery.refund_fleet_ldflag(repo, slots, pricing_hub=hub)
                with self.assertRaises(ValueError):
                    recovery.refund_fleet_ldflag(repo, dict(slots, blue=(contract, hub, reviewed)), pricing_hub=hub)
                with self.assertRaises(ValueError):
                    recovery.refund_fleet_ldflag(repo, slots, pricing_hub=binary)

            def build(revision, expected=reviewed):
                slots = {role: (revision, binary, expected) for role in recovery.ROLES}
                return recovery.refund_fleet_ldflag(repo, slots)

            with patch.multiple(recovery, FIX=fix, PAID_REPLAY=replay, PAID_REPLAY_BINARY=reviewed):
                self.assertIn(fix + ':' + reviewed, build(fix))
                self.assertEqual(build(replay).count(replay + ':' + reviewed), 3)
                with self.assertRaises(subprocess.CalledProcessError):
                    build(child)
                with patch.object(recovery, 'PAID_REPLAY', contract):
                    with self.assertRaises(subprocess.CalledProcessError):
                        build(contract)
                binary.write_bytes(b'unreviewed')
                with self.assertRaises(ValueError):
                    build(replay)
                with self.assertRaises(ValueError):
                    build(replay, hashlib.sha256(binary.read_bytes()).hexdigest())
