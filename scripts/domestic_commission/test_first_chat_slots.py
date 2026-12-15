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
