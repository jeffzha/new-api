import hashlib
import json
import os
from pathlib import Path
import tempfile
import unittest

from gateway_commission_assets import stage, stage_retail


def sha(data):
    return hashlib.sha256(data).hexdigest()


@unittest.skipUnless(os.name == 'posix', 'requires release host filesystem semantics')
class CommissionAssets(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name).resolve()
        self.old = '/static/js/other.33333333.js'
        self.entry = '/static/js/index.11111111.js'
        self.chunk = '/static/js/async/x.22222222.js'
        self.additions = {self.entry: b'entry', self.chunk: b'chunk'}
        self.manifest = dict(release='d'*40, entries=[self.entry], files={self.old: sha(b'old'),
                             **{p: sha(data) for p, data in self.additions.items()}})
        (self.root / 'static/js/async').mkdir(parents=True)
        self.path(self.old).write_bytes(b'old')
        self.guard = lambda: True
        self.checked = []

    def path(self, name):
        return self.root / name[1:]

    def check(self, name, expected):
        self.checked.append(name)
        return sha(self.path(name).read_bytes()) == expected

    def publish(self):
        pin = sha(json.dumps(self.manifest, separators=(',', ':'), sort_keys=True).encode())
        return stage(self.root, self.manifest, pin=pin, additions=self.additions,
                     guard=self.guard, verify=self.check)

    def test_retail_cannot_replace_generic_or_accept_unreviewed_files(self):
        with self.assertRaisesRegex(ValueError, 'unreviewed inventory'):
            stage_retail(self.root, self.manifest, additions=self.additions,
                         guard=self.guard, verify=self.check)
        self.assertFalse(self.path(self.entry).exists())
        self.assertEqual(self.checked, [])

    def test_regular_assets_still_reject_paired_notices(self):
        notice = self.chunk + '.LICENSE.txt'
        self.additions[notice] = b'notice'
        self.manifest['files'][notice] = sha(b'notice')
        with self.assertRaisesRegex(ValueError, 'not an approved missing chunk'):
            self.publish()
        self.assertFalse(self.path(notice).exists())
        self.assertFalse(self.path(self.chunk).exists())

    def test_immutable_and_complete(self):
        old = self.path(self.old).stat().st_ino
        self.assertEqual(self.publish()['verified'], 3)
        self.assertEqual(set(self.checked), set(self.manifest['files']))
        self.assertEqual(self.path(self.old).stat().st_ino, old)
        with self.assertRaises(ValueError):
            self.publish()

    def test_existing_conflict_and_symlink_refused(self):
        self.path(self.old).write_bytes(b'conflict')
        with self.assertRaises(ValueError):
            self.publish()
        self.path(self.old).write_bytes(b'old')
        self.path(self.entry).symlink_to(self.path(self.old))
        with self.assertRaises(ValueError):
            self.publish()
        self.assertFalse(self.path(self.chunk).exists())
        self.assertEqual(self.path(self.old).read_bytes(), b'old')

    def test_abort_after_chunk_never_exposes_new_entry(self):
        self.guard = lambda: not self.path(self.chunk).exists()
        with self.assertRaisesRegex(ValueError, 'changed before publish'):
            self.publish()
        self.assertFalse(self.path(self.entry).exists())
        self.assertEqual(self.path(self.chunk).read_bytes(), b'chunk')

    def test_concurrent_creator_preserved(self):
        def guard():
            if self.path(self.chunk).exists():
                self.path(self.entry).write_bytes(b'other publisher')
            return True
        self.guard = guard
        with self.assertRaises(FileExistsError):
            self.publish()
        self.assertEqual(self.path(self.entry).read_bytes(), b'other publisher')

    def test_mismatch_does_not_grant_readiness(self):
        self.check = lambda name, expected: name != self.chunk
        with self.assertRaisesRegex(ValueError, 'public response differs'):
            self.publish()

    def test_tampered_payload_fails_before_publishing(self):
        self.additions[self.entry] = b'bad'
        with self.assertRaises(ValueError):
            self.publish()
        self.assertFalse(self.path(self.chunk).exists())
