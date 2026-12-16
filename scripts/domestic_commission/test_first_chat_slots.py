import hashlib
import os
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

import first_chat_slots as slots


@unittest.skipUnless(os.name == 'posix', 'Linux release directory and process identities')
class FirstChatSlotsTest(unittest.TestCase):
    def setUp(self):
        private = tempfile.TemporaryDirectory(dir='/tmp')
        self.addCleanup(private.cleanup)
        self.options = dict(tenant=slots.TENANT, identity=(7, 8, 9), directory=Path(private.name))
        self.nodes = {r: ({'OPS_GATEWAY_ID': 'gateway-production', 'OPS_PUSH_KEY_ID': 'gateway-production',
                           'SQL_DSN': 'fixture-only'}, ['/opt/a:/new-api:ro']) for r in slots.ROLES}

    def test_only_two_scoped_additions_without_grants_or_secrets(self):
        values = slots.prepare(self.nodes, **self.options)
        self.assertEqual(set(values), set(slots.ROLES))
        for value in values.values():
            self.assertEqual(value['environment'], {slots.SCOPE: '7:8:9', slots.DIRECTORY: slots.TARGET})
            self.assertTrue(value['bind'].endswith(':' + slots.TARGET + ':ro'))
        self.assertNotIn(slots.SCOPE, self.nodes['green'][0])

    def test_no_implicit_fallback_or_global_enablement(self):
        for k, v in [('OPS_GATEWAY_ID', 'gateway-overseas'), ('AGENCY_COMPONENT_BILLING_ENABLED', '1'),
                     ('AGENCY_DOMESTIC_COMMISSION_PLAN_ENABLED', 'true'), (slots.SCOPE, '7:8:10')]:
            with self.subTest(key=k), patch.dict(self.nodes['standby'][0], {k: v}), self.assertRaises(ValueError):
                slots.prepare(self.nodes, **self.options)
        for override in [dict(tenant='other'), dict(identity=(7, 8, '*')), dict(identity=(7, 8, True))]:
            with self.assertRaises(ValueError):
                slots.prepare(self.nodes, **(self.options | override))
        self.nodes.pop('standby')
        with self.assertRaises(ValueError):
            slots.prepare(self.nodes, **self.options)

    def test_refuse_shared_mount_or_prior_attempt(self):
        for bind in ['/tmp:/another-path:rw', '/opt/a:/run:ro', '/opt/a:/run/domestic-first-chat/child:ro']:
            with self.subTest(bind=bind), self.assertRaises(ValueError):
                slots.prepare(self.nodes | {'green': (self.nodes['green'][0], [bind])}, **self.options)
        directory = self.options['directory']
        directory.chmod(0o750)
        with self.assertRaises(ValueError):
            slots.prepare(self.nodes, **self.options)
        directory.chmod(0o700)
        (directory / 'first.sock').touch()
        with self.assertRaises(ValueError):
            slots.prepare(self.nodes, **self.options)

    def test_binding_rechecks_all_slots_even_without_a_container_restart(self):
        with tempfile.TemporaryDirectory(dir='/tmp') as private:
            proc = Path(private)
            pins = {}
            directory = self.options['directory']
            for pid, role in enumerate(slots.ROLES, 10):
                root = proc / str(pid)
                (root / 'root/run').mkdir(parents=True)
                (root / 'root' / slots.TARGET[1:]).symlink_to(directory)
                (root / 'status').write_text(f'Uid:\t0\t{os.geteuid()}\t0\t0\n')
                (root / 'stat').write_text(f'{pid} (gateway) S ' + '0 ' * 18 + '701\n')
                (root / 'exe').write_bytes(role.encode())
                pins[role] = (f'{pid:064x}', hashlib.sha256(role.encode()).hexdigest())

            def fake_path(p):
                return proc if str(p) == '/proc' else Path(p)

            def check(change):
                seen = []

                def inspect(cid):
                    pid = int(cid, 16)
                    seen.append(pid)
                    env = self.nodes['blue'][0] | {slots.SCOPE: '7:8:9', slots.DIRECTORY: slots.TARGET}
                    mount = dict(Type='bind', Source=str(directory), Destination=slots.TARGET, RW=False)
                    if pid == 11 and seen.count(pid) == 2:
                        change(proc / str(pid), env, mount)
                    return dict(Id=cid, State=dict(Pid=pid, Status='running', Health={'Status': 'healthy'},
                                StartedAt='unchanged', Restarting=False, Paused=False), RestartCount=0,
                                Config=dict(Entrypoint=['/new-api'], Env=[f'{k}={v}' for k, v in env.items()]),
                                HostConfig={}, Mounts=[mount])

                with patch.object(slots, 'Path', fake_path):
                    return slots.operator_binding(inspect, pins, guard=lambda: None, **self.options)

            self.assertEqual(check(lambda *_: None)[slots.PRODUCERS], '10:701,11:701,12:701')
            with self.assertRaisesRegex(ValueError, 'read-only'):
                check(lambda _, env, mount: mount.update(RW=True))
            with self.assertRaisesRegex(ValueError, 'scope'):
                check(lambda _, env, mount: env.update({slots.SCOPE: '7:8:10'}))
            with self.assertRaisesRegex(ValueError, 'executable'):
                check(lambda root, *_: (root / 'exe').write_bytes(b'replaced'))
