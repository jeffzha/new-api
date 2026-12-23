import hashlib
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import patch

import tier_recovery as recovery


class TierProducerReview(unittest.TestCase):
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
