import os
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

import hub_drain as hub
from integrated import LegacyHubRun


class HubDrain(unittest.TestCase):
    def setUp(self):
        self.name = 'cn-agency-current-worker'
        self.nonce = 'B'*26
        self.run = LegacyHubRun(self.name, 'c'*64, 'sha256:'+'1'*64, '2026-12-16T01:10:00Z',
                                0, 101, 102, '9'*64, 'e'*64)
        self.lines = [f'[SYS] 2026/12/16 - 09:10:00 | agency worker {verb} instance="{self.name}" run={self.nonce} '
                      for verb in ('drain-only ready', 'started', 'drain requested', 'drained')]

    def test_complete_history_and_only_this_start(self):
        for length in (2, 3, 4):
            text = '\n'.join(['other record']+self.lines[:length])
            self.assertEqual(hub._phase(text, self.name, self.nonce), hub._ORDER[length-1])
        a, b, c, d = self.lines
        for history in [[], [a], [b, c, d], [b, a], [a, b, d], [a, b, c, c], [a, b, c, d, a],
                        [a, b, c.replace(self.name, 'wrong')], [a, b, c.replace(self.nonce, 'C'*26)],
                        ['log body '+a, b], [a, b+'suffix']]:
            with self.assertRaises(ValueError):
                hub._phase('\n'.join(history), self.name, self.nonce)

    def test_old_unknown_or_ambiguous_never_opens_process(self):
        from dataclasses import replace
        with patch.object(os, 'pidfd_open') as opened:
            for sha, nonce, pid in [(hub._NO_DRAIN_D8ACE7402, self.nonce, 102), ('', self.nonce, 102),
                                    ('1'*64, self.nonce, 101), ('1'*64, 'B', 102)]:
                with self.assertRaises(ValueError):
                    hub.drain(replace(self.run, hub_sha256=sha, hub_pid=pid), approved_binary=sha,
                              nonce=nonce, inspect=None, logs=None, guard=None, request=True)
            opened.assert_not_called()

    def test_once_only_intent_survives_lost_response_and_fsync_failure(self):
        with tempfile.TemporaryDirectory() as tmp:
            # Model a root-owned parent tree; keep real openat, fsync and O_EXCL.
            actual = os.fstat
            def trusted(fd):
                st = actual(fd)
                return st if not hub.stat.S_ISDIR(st.st_mode) else os.stat_result(
                    (hub.stat.S_IFDIR | 0o700, st.st_ino, st.st_dev, st.st_nlink, 0, *st[5:]))
            def reserve(nonce=self.nonce):
                hub._reserve(tmp, self.run, nonce)
            with patch.object(os, 'fstat', side_effect=trusted):
                reserve()
                with self.assertRaises(FileExistsError):
                    reserve()
                with patch.object(os, 'fsync', side_effect=OSError), self.assertRaises(OSError):
                    reserve('D'*26)
                with self.assertRaises(FileExistsError):
                    reserve('D'*26)
                (Path(tmp)/'link').symlink_to(tmp)
                with self.assertRaises(OSError):
                    hub._reserve(Path(tmp)/'link', self.run, 'E'*26)
        for bad in (None, 'relative', '/trusted/../moved'):
            with self.assertRaises(ValueError):
                hub._reserve(bad, self.run, self.nonce)
