import hashlib
import json
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch

import gateway_commission_assets as assets


@unittest.skipUnless(sys.platform == 'linux', 'requires Linux procfs')
class BoundAssets(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name)
        exe = self.root / 'new-api'
        shutil.copyfile(shutil.which('sleep'), exe)
        exe.chmod(0o500)
        self.proc = subprocess.Popen(['sleep', '40'], executable=exe)
        self.addCleanup(self.proc.wait, 4)
        self.addCleanup(self.proc.terminate)
        self.entry = '/static/js/current.js'
        self.chunk = '/static/chunk.css'
        self.doc = dict(entries=[self.entry], release='a'*40,
                        files={self.entry: 'c'*64, self.chunk: 'f'*64})
        self.pin = dict(containerId='1'*64, imageId='sha256:'+'2'*64, revision='a'*40,
                        binarySha256=hashlib.sha256(exe.read_bytes()).hexdigest(),
                        manifest=hashlib.sha256(json.dumps(self.doc, separators=(',', ':'), sort_keys=True).encode()).hexdigest())
        self.node = dict(Id=self.pin['containerId'], Image=self.pin['imageId'], RestartCount=0,
                         Config=dict(Entrypoint=['/new-api'], Labels={'org.opencontainers.image.revision': 'a'*40}),
                         State=dict(Status='running', Paused=False, Restarting=False, Pid=self.proc.pid,
                                    StartedAt='boot1', Health=dict(Status='healthy')), HostConfig=dict(Init=False),
                         Mounts=[dict(Destination='/new-api', Type='bind', RW=False, Source=str(exe))])
        # The executable is real. Model only the container-root bind in this namespace.
        original = Path.samefile
        def samefile(path, other):
            if path == Path('/proc', str(self.proc.pid), 'root/new-api'):
                return original(exe, other)
            return original(path, other)
        self.enterContext(patch.object(Path, 'samefile', samefile))
        self.opts = dict(inspect=lambda cid: self.node, guard=lambda: True, landing=lambda n: [self.entry],
                         direct=lambda n, name, h: name == self.entry, public=lambda name, h: True)

    def check(self):
        return assets.verify_bound(self.root, self.doc, self.pin, **self.opts)

    def test_independent_receipt(self):
        old = self.root / 'base-image.json'
        old.write_text('old release')
        receipt = self.check()
        self.assertEqual((receipt['processId'], receipt['files']), (self.proc.pid, 2))
        self.assertEqual(old.read_text(), 'old release')
        self.node['Id'] = '3'*64
        with self.assertRaises(ValueError):
            self.check()

    def test_exchange_under_same_base_image(self):
        def exchange(name, expected):
            if name == self.chunk:
                (self.root / 'new-api').rename(self.root / 'prior')
                shutil.copy2(self.root / 'prior', self.root / 'new-api')
            return True
        self.opts['public'] = exchange
        with self.assertRaisesRegex(ValueError, 'unverified executable'):
            self.check()

    def test_stale_or_partial(self):
        for k, f in [('landing', lambda n: ['/static/js/prior.js']), ('direct', lambda *args: False),
                     ('public', lambda n, h: n != self.chunk), ('guard', lambda: False)]:
            with self.subTest(k), patch.dict(self.opts, {k: f}), self.assertRaises(ValueError):
                self.check()
        self.pin['binarySha256'] = 'd'*64
        with self.assertRaisesRegex(ValueError, 'binary mismatch'):
            self.check()

    def test_no_mixed_epoch(self):
        def restart(name, expected):
            self.node['State']['StartedAt'] = 'boot2'
            return True
        self.opts['public'] = restart
        with self.assertRaisesRegex(ValueError, 'process changed'):
            self.check()
