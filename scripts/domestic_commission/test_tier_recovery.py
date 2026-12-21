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
