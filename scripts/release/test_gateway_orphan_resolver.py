import os
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

import gateway_orphan_resolver as op


@unittest.skipUnless(hasattr(os, 'pwrite'), 'Linux only')
class OrphanRepair(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.file = Path(tmp.name)/'fake-resolver'
        self.before = op.body('172.19.0.27')
        self.after = op.body('172.19.0.45')
        self.file.write_bytes(self.before)
        patcher = patch.object(op, 'inspect_bind')
        self.addCleanup(patcher.stop)
        self.inspector = patcher.start()
        self.log = []

    def perform(self, approve=lambda: True, watch=lambda: True):
        fd = os.open(self.file, os.O_RDWR)
        with patch.object(op.os, 'open', return_value=fd):
            op.repair(pid=76, identity=(1, 1), previous='172.19.0.27', target='172.19.0.45',
                      before=approve, observe=watch,
                      restored=lambda: self.log.append(self.file.read_bytes()) is None)

    def test_restore_on_missed_health(self):
        with self.assertRaisesRegex(RuntimeError, 'observation'):
            self.perform(watch=lambda: False)
        self.assertEqual(self.log, [self.before])

    def test_preserve_foreign_change(self):
        with self.assertRaisesRegex(RuntimeError, 'rollback-conflict'):
            self.perform(watch=lambda: self.file.write_bytes(b'altered'))
        self.assertEqual(self.file.read_bytes(), b'altered')

    def test_recheck_before_change(self):
        def race():
            self.file.write_bytes(b'drift')
            return True
        with self.assertRaisesRegex(RuntimeError, 'changed-before-repair'):
            self.perform(approve=race)
        self.assertEqual(self.file.read_bytes(), b'drift')

    def test_restore_after_short_write(self):
        raw_write = os.pwrite
        calls = []
        def short(fd, data, offset):
            calls.append(data)
            return raw_write(fd, data[:1] if len(calls) == 1 else data, offset)
        with patch.object(os, 'pwrite', short), self.assertRaisesRegex(RuntimeError, 'short-write'):
            self.perform()
        self.assertEqual(self.log, [self.before])
        self.assertEqual(calls, [b'45', b'27'])

    def test_refuse_unrelated_resolver_and_unapproved_address(self):
        self.file.write_bytes(b'nameserver 127.0.0.11\n')
        with self.assertRaisesRegex(RuntimeError, 'preflight'):
            self.perform()
        with self.assertRaisesRegex(RuntimeError, 'unexpected-network'):
            op.body('127.0.0.1')
        self.assertFalse(self.log)
