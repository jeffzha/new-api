import asyncio
import contextlib
import hashlib
import json
import os
from pathlib import Path
import shutil
import signal
import socket
import ssl
import subprocess
import sys
import tempfile
import unittest

from financial_entry import (ConfigurationError, Entry, atomic_write, endpoint,
                             load_policy, load_route, switch_route)


IDENTITY = 'spiffe://agency.nexus-reach.com/domestic-product/ops-withdrawals'
SERVER_NAME = 'gateway-commission.domestic-product.agency.nexus-reach.com'


def free_port():
    with socket.socket() as listener:
        listener.bind(('127.0.0.1', 0))
        return listener.getsockname()[1]


class FinancialEntryTests(unittest.IsolatedAsyncioTestCase):
    @classmethod
    def setUpClass(cls):
        cls.directory = tempfile.TemporaryDirectory(prefix='financial-entry-mtls-')
        cls.root = Path(cls.directory.name)

        def openssl(*args):
            subprocess.run(['openssl', *map(str, args)], check=True, stdout=subprocess.DEVNULL,
                           stderr=subprocess.DEVNULL, timeout=15)

        openssl('req', '-x509', '-newkey', 'ed25519', '-noenc', '-days', '1',
                '-subj', '/CN=isolated financial entry CA', '-addext', 'basicConstraints=critical,CA:TRUE',
                '-keyout', cls.root/'ca-key.pem', '-out', cls.root/'ca.pem')
        for name, san, usage in (
            ('server', 'DNS:'+SERVER_NAME, 'serverAuth'),
            ('ops', 'URI:'+IDENTITY, 'clientAuth'),
            ('overseas', 'URI:spiffe://agency.nexus-reach.com/overseas-product/ops-withdrawals', 'clientAuth'),
        ):
            ext = cls.root/(name+'.ext')
            ext.write_text('basicConstraints=critical,CA:FALSE\nsubjectAltName='+san+
                           '\nextendedKeyUsage='+usage+'\n')
            openssl('req', '-new', '-newkey', 'ed25519', '-noenc', '-subj', '/CN='+name,
                    '-keyout', cls.root/(name+'-key.pem'), '-out', cls.root/(name+'.csr'))
            openssl('x509', '-req', '-in', cls.root/(name+'.csr'), '-CA', cls.root/'ca.pem',
                    '-CAkey', cls.root/'ca-key.pem', '-CAcreateserial', '-days', '1',
                    '-extfile', ext, '-out', cls.root/(name+'.pem'))
        cls.server_context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        cls.server_context.minimum_version = ssl.TLSVersion.TLSv1_3
        cls.server_context.load_cert_chain(cls.root/'server.pem', cls.root/'server-key.pem')
        cls.server_context.load_verify_locations(cls.root/'ca.pem')
        cls.server_context.verify_mode = ssl.CERT_REQUIRED

    @classmethod
    def tearDownClass(cls):
        cls.directory.cleanup()

    def client_context(self, identity='ops'):
        context = ssl.create_default_context(ssl.Purpose.SERVER_AUTH, cafile=self.root/'ca.pem')
        context.minimum_version = ssl.TLSVersion.TLSv1_3
        if identity:
            context.load_cert_chain(self.root/(identity+'.pem'), self.root/(identity+'-key.pem'))
        return context

    async def asyncSetUp(self):
        self.case_dir = Path(tempfile.mkdtemp(prefix='case-', dir=self.root))
        self.servers = {}
        self.handlers = set()
        self.events = []
        self.expected_handshake_failures = 0
        self.loop_errors = []
        def handle_loop_error(loop, context):
            exc = context.get('exception')
            if context.get('message') == 'Error on transport creation for incoming connection' and isinstance(exc, (ConnectionError, ssl.SSLError)):
                self.expected_handshake_failures += 1
                return
            self.loop_errors.append(context)
            loop.default_exception_handler(context)
        asyncio.get_running_loop().set_exception_handler(handle_loop_error)
        self.blue = free_port()
        self.green = free_port()
        self.port = free_port()
        while len({self.blue, self.green, self.port}) != 3:
            self.port = free_port()
            self.green = free_port()
        self.policy_path = self.case_dir/'policy.json'
        self.route_path = self.case_dir/'route.json'
        atomic_write(self.policy_path, {
            'schemaVersion': 1,
            'listen': {'host':'127.0.0.1','port':self.port},
            'targets': {'blue':{'host':'127.0.0.1','port':self.blue},
                        'green':{'host':'127.0.0.1','port':self.green}},
            'maxConnections': 8, 'connectTimeoutSeconds': 1,
            'idleTimeoutSeconds': 10, 'maxConnectionSeconds': 20,
            'drainTimeoutSeconds': 20,
        })
        for slot, port in (('blue', self.blue), ('green', self.green)):
            await self.start_source(slot, port)
        await asyncio.to_thread(switch_route, self.policy_path, self.route_path, 'blue', 0, True)
        self.policy = load_policy(self.policy_path)
        self.entry = Entry(self.policy, self.route_path)
        await self.entry.start()

    async def start_source(self, slot, port):
        async def handler(reader, writer):
            task = asyncio.current_task()
            self.handlers.add(task)
            try:
                peer = writer.get_extra_info('peercert')
                if ('URI', IDENTITY) not in peer.get('subjectAltName', ()):
                    self.events.append(('identity-rejected', slot))
                    return
                request = await asyncio.wait_for(reader.readline(), 5)
                value = json.loads(request)
                self.assertEqual(value, {'event_id':'local-only-original-settlement'})
                self.events.append(('request', slot))
                writer.write((json.dumps({'source':slot, 'event_id':value['event_id']})+'\n').encode())
                await writer.drain()
                self.assertEqual(await asyncio.wait_for(reader.readline(), 5), b'commit\n')
                writer.write(b'locked\n'); await writer.drain()
                self.assertEqual(await asyncio.wait_for(reader.readline(), 5), b'done\n')
                writer.write(b'complete\n'); await writer.drain()
                self.events.append(('complete', slot))
            except (ConnectionError, ssl.SSLError, TimeoutError, json.JSONDecodeError):
                self.events.append(('disconnected', slot))
            finally:
                writer.close()
                with contextlib.suppress(ConnectionError, ssl.SSLError):
                    await writer.wait_closed()
                self.handlers.discard(task)
        self.servers[slot] = await asyncio.start_server(handler, '127.0.0.1', port,
                                                       ssl=self.server_context, ssl_handshake_timeout=2)

    async def asyncTearDown(self):
        for server in self.servers.values():
            server.close()
            await server.wait_closed()
        await self.entry.shutdown()
        for task in list(self.handlers):
            task.cancel()
        if self.handlers:
            await asyncio.gather(*list(self.handlers), return_exceptions=True)
        self.assertEqual(self.loop_errors, [])
        shutil.rmtree(self.case_dir)

    async def connect(self, identity='ops'):
        reader, writer = await asyncio.wait_for(asyncio.open_connection(
            '127.0.0.1', self.port, ssl=self.client_context(identity),
            server_hostname=SERVER_NAME, ssl_handshake_timeout=2), 3)
        # End-to-end certificate matches the original source, not an entry cert.
        actual = writer.get_extra_info('ssl_object').getpeercert(binary_form=True)
        expected = ssl.PEM_cert_to_DER_cert((self.root/'server.pem').read_text())
        self.assertEqual(hashlib.sha256(actual).hexdigest(), hashlib.sha256(expected).hexdigest())
        writer.write(b'{"event_id":"local-only-original-settlement"}\n')
        await writer.drain()
        return reader, writer

    async def begin(self):
        reader, writer = await self.connect()
        head = json.loads(await asyncio.wait_for(reader.readline(), 3))
        return reader, writer, head['source']

    async def complete(self, reader, writer):
        writer.write(b'commit\n'); await writer.drain()
        self.assertEqual(await asyncio.wait_for(reader.readline(), 3), b'locked\n')
        writer.write(b'done\n'); await writer.drain()
        self.assertEqual(await asyncio.wait_for(reader.readline(), 3), b'complete\n')
        writer.close()
        await writer.wait_closed()

    async def test_real_mtls_ndjson_inflight_survives_blue_green_and_rollback(self):
        old_r, old_w, old_slot = await self.begin()
        self.assertEqual(old_slot, 'blue')
        result = await asyncio.to_thread(switch_route, self.policy_path, self.route_path, 'green', 1, True)
        self.assertEqual(result['route']['generation'], 2)
        new_r, new_w, new_slot = await self.begin()
        self.assertEqual(new_slot, 'green')
        await self.complete(old_r, old_w)
        await self.complete(new_r, new_w)
        await asyncio.to_thread(switch_route, self.policy_path, self.route_path, 'blue', 2, True)
        r, w, slot = await self.begin()
        self.assertEqual(slot, 'blue')
        await self.complete(r, w)
        self.assertEqual(self.events.count(('complete', 'blue')), 2)
        self.assertEqual(self.events.count(('complete', 'green')), 1)

    async def test_stale_operator_and_invalid_switch_leave_route_unchanged(self):
        before = self.route_path.read_bytes()
        for slot, generation in (('outside', 1), ('green', 0), ('green', True)):
            with self.assertRaises(ConfigurationError):
                await asyncio.to_thread(switch_route, self.policy_path, self.route_path, slot, generation, True)
            self.assertEqual(before, self.route_path.read_bytes())
        preview = await asyncio.to_thread(switch_route, self.policy_path, self.route_path, 'green', 1, False)
        self.assertFalse(preview['applied'])
        self.assertEqual(before, self.route_path.read_bytes())

    async def test_invalid_route_rejects_new_connections_without_touching_inflight(self):
        r, w, slot = await self.begin()
        valid = load_route(self.route_path, self.policy)
        atomic_write(self.route_path, dict(valid, slot='foreign-gateway'))
        with self.assertRaises((ConnectionError, ssl.SSLError, TimeoutError)):
            await self.connect()
        await self.complete(r, w)
        atomic_write(self.route_path, valid)
        new_r, new_w, new_slot = await self.begin()
        self.assertEqual(new_slot, 'blue')
        await self.complete(new_r, new_w)

    async def test_target_failure_precheck_and_pinned_connection(self):
        r, w, slot = await self.begin()
        self.servers['green'].close()
        await self.servers['green'].wait_closed()
        before = self.route_path.read_bytes()
        with self.assertRaises(ConfigurationError):
            await asyncio.to_thread(switch_route, self.policy_path, self.route_path, 'green', 1, True)
        self.assertEqual(before, self.route_path.read_bytes())
        # Stopping blue's accept listener is not permission to kill its already
        # pinned TLS stream. It still finishes on that original source.
        self.servers['blue'].close()
        with self.assertRaises((ConnectionError, ssl.SSLError, TimeoutError)):
            await self.connect()
        await self.complete(r, w)
        await self.servers['blue'].wait_closed()
        self.assertIn(('complete','blue'), self.events)

    async def test_service_recreation_uses_persisted_green_route(self):
        await asyncio.to_thread(switch_route, self.policy_path, self.route_path, 'green', 1, True)
        await self.entry.shutdown()
        self.entry = Entry(load_policy(self.policy_path), self.route_path)
        await self.entry.start()
        r, w, slot = await self.begin()
        self.assertEqual(slot, 'green')
        await self.complete(r, w)

    async def test_selected_target_dies_without_fallback_or_harming_other_slot_stream(self):
        old_r, old_w, _ = await self.begin()
        self.servers['green'].close()
        await self.servers['green'].wait_closed()
        # switch_route probes TCP only. Observe that probe through EOF before
        # killing the target, without racing asyncio's TLS transport creation.
        loop = asyncio.get_running_loop()
        with socket.socket() as probe:
            probe.setblocking(False)
            probe.bind(('127.0.0.1', self.green))
            probe.listen(1)
            await asyncio.to_thread(switch_route, self.policy_path, self.route_path, 'green', 1, True)
            client, _ = await asyncio.wait_for(loop.sock_accept(probe), 2)
            with client:
                self.assertEqual(await asyncio.wait_for(loop.sock_recv(client, 1), 2), b'')
        with self.assertRaises((ConnectionError, ssl.SSLError, TimeoutError)):
            await self.connect()
        await self.complete(old_r, old_w)
        self.assertEqual(self.events.count(('request', 'blue')), 1)
        self.assertEqual(self.events.count(('request', 'green')), 0)

    async def test_changed_policy_hash_is_not_silently_applied_to_running_entry(self):
        r, w, _ = await self.begin()
        valid = load_route(self.route_path, self.policy)
        atomic_write(self.route_path, dict(valid, policySha256='0'*64))
        with self.assertRaises((ConnectionError, ssl.SSLError, TimeoutError)):
            await self.connect()
        await self.complete(r, w)

    async def test_connection_bound_preserves_existing_eight_sessions(self):
        sessions = [await self.begin() for _ in range(8)]
        with self.assertRaises((ConnectionError, ssl.SSLError, TimeoutError)):
            await self.connect()
        for reader, writer, slot in sessions:
            self.assertEqual(slot, 'blue')
            await self.complete(reader, writer)
        self.assertEqual(self.events.count(('complete','blue')), 8)

    async def test_route_operator_lock_is_nonblocking_and_cas_protected(self):
        import fcntl
        lock_path = self.route_path.with_name(self.route_path.name+'.lock')
        with lock_path.open('r+b') as lock:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
            with self.assertRaises(ConfigurationError):
                await asyncio.to_thread(switch_route, self.policy_path, self.route_path, 'green', 1, True)
        self.assertEqual(load_route(self.route_path, self.policy)['generation'], 1)

    async def test_wrong_and_missing_client_identity_rejected_by_original_source(self):
        for identity in ('overseas', None):
            with self.subTest(identity=identity):
                try:
                    r, w = await self.connect(identity)
                    self.assertEqual(await asyncio.wait_for(r.read(), 3), b'')
                    w.close()
                    with contextlib.suppress(ConnectionError, ssl.SSLError):
                        await w.wait_closed()
                except (ConnectionError, ssl.SSLError):
                    pass
        self.assertIn(('identity-rejected','blue'), self.events)
        self.assertNotIn(('request','blue'), self.events)

    async def test_sigterm_stops_new_accepts_and_drains_original_ndjson(self):
        await self.entry.shutdown()
        process = await asyncio.create_subprocess_exec(
            sys.executable, Path(__file__).with_name('financial_entry.py'), 'serve',
            '--policy', self.policy_path, '--route', self.route_path,
            stdout=asyncio.subprocess.PIPE, stderr=asyncio.subprocess.PIPE)
        try:
            ready = await asyncio.wait_for(process.stdout.readline(), 3)
            self.assertIn(b'ready', ready)
            r, w, slot = await self.begin()
            process.send_signal(signal.SIGTERM)
            await asyncio.sleep(.1)
            self.assertIsNone(process.returncode)
            with self.assertRaises((ConnectionError, ssl.SSLError, TimeoutError)):
                await self.connect()
            await self.complete(r, w)
            self.assertEqual(await asyncio.wait_for(process.wait(), 3), 0)
            self.assertIn(b'drained', await process.stdout.read())
        finally:
            if process.returncode is None:
                process.kill()
                await process.wait()

    async def test_route_and_policy_reject_symlink_and_unsafe_endpoints(self):
        for value in (
            {'host':'0.0.0.0','port':443}, {'host':'8.8.8.8','port':443},
            {'host':'localhost','port':443}, {'host':'127.0.0.1','port':0},
            {'host':'169.254.169.254','port':80}, {'host':'224.0.0.1','port':80},
            {'host':'127.0.0.1','port':True}, {'host':'127.0.0.1','port':443,'extra':1},
        ):
            with self.subTest(value=value), self.assertRaises(ConfigurationError):
                endpoint(value)
        symlink = self.case_dir/'untrusted.json'
        symlink.symlink_to(self.route_path)
        with self.assertRaises(ConfigurationError):
            load_route(symlink, self.policy)
        os.chmod(self.route_path, 0o666)
        with self.assertRaises(ConfigurationError):
            load_route(self.route_path, self.policy)
        os.chmod(self.route_path, 0o600)
        value = json.loads(self.policy_path.read_text())
        atomic_write(self.policy_path, dict(value, maxConnections=65))
        with self.assertRaises(ConfigurationError):
            load_policy(self.policy_path)


if __name__ == '__main__':
    unittest.main(verbosity=2)
