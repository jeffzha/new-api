"""DNS control is read-only after domestic native ingress adoption."""
import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

import ensure_gateway_private_dns as resolver


class EntryResolverTests(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.marker = Path(tmp.name)/'marker'
        self.network = 'new-api-seedance_edge'
        self.marker.write_text(json.dumps(dict(mode='private-dns', snapshotSite='gateway-production',
                                               caddy='entry', caddyId='a'*64, dns='resolver', network=self.network)))
        self.ip = '172.19.0.45'
        self.entry = dict(Id='a'*64, Name='/entry', State=dict(Running=True, Pid=122),
                          Args=['run', '--config', '/etc/caddy/entry.json'],
                          Mounts=[dict(Type='bind', Destination='/etc/caddy', RW=False)],
                          HostConfig=dict(Dns=[self.ip], DnsOptions=['timeout:1', 'attempts:1']),
                          NetworkSettings=dict(Networks={self.network:dict(NetworkID='net'),
                                                          'model-mock-net':{}, 'cn-gateway-backup-compat':{}}))
        self.server = dict(Id='b'*64, Name='/resolver', State=dict(Running=True, Pid=123),
                           NetworkSettings=dict(Networks={self.network:dict(NetworkID='net', IPAddress=self.ip,
                                                                            IPAMConfig=dict(IPv4Address=self.ip))}))
        self.live = b'nameserver 127.0.0.11\noptions timeout:1 attempts:1 ndots:0\n'
        self.mutations = []
        self.after_copy = lambda: None
        run = patch.object(resolver, 'run', side_effect=self.command)
        run.start()
        self.addCleanup(run.stop)

    def command(self, phase, *cmd):
        if cmd[:2] == ('docker', 'inspect'):
            return json.dumps([{'entry':self.entry, 'resolver':self.server}[cmd[2]]])
        if cmd[:2] == ('docker', 'exec'):
            self.assertEqual(cmd[2:], ('a'*64, 'cat', '/etc/resolv.conf'))
            return self.live
        self.mutations.append(phase)
        if phase == 'copy-resolver':
            self.assertEqual(cmd[-1], 'a'*64+':/tmp/gateway-resolv.private')
            self.after_copy()
        elif phase == 'bind-resolver':
            self.assertEqual(cmd[:3], ('nsenter', '-t', '122'))
            self.live = (self.marker.parent/'resolv.private').read_bytes()
        else:
            self.fail('unexpected mutation')

    def legacy(self):
        self.entry['Args'][-1] = '/etc/caddy/Caddyfile'
        self.entry['HostConfig']['Dns'] = []
        self.entry['Mounts'][0]['Destination'] = '/etc/caddy/Caddyfile'

    def test_network_loss_and_ambiguous_config_never_trigger_legacy_repair(self):
        del self.entry['NetworkSettings']['Networks']['model-mock-net']
        with self.assertRaisesRegex(resolver.Deferred, 'native-networks'):
            resolver.once(self.marker)
        self.entry.update(Args=['run','--config','/etc/caddy/Caddyfile'], HostConfig={'Dns':[]})
        with self.assertRaisesRegex(resolver.Deferred, 'unsupported-entry'):
            resolver.once(self.marker)
        self.assertFalse(self.mutations)

    def test_native_is_read_only_even_on_drift(self):
        self.assertEqual(resolver.once(self.marker), 'native-verified')
        for key, value in [('Dns', ['172.19.0.27']), ('DnsOptions', ['timeout:1', 'attempts:1', 'ndots:0']),
                           ('ExtraHosts', ['alias:10.0.0.1']), ('DnsSearch', ['site']), ('Links', ['old'])]:
            with self.subTest(key=key), patch.dict(self.entry['HostConfig'], {key:value}), self.assertRaises(resolver.Deferred):
                resolver.once(self.marker)
        for item, changes in [(self.entry['Mounts'][0], {'RW':True}), (self.entry, {'Args':['run']}),
                              (self.entry, {'Id':'c'*64}), (self.server, {'Name':'/replacement'}),
                              (self.server['NetworkSettings']['Networks'][self.network], {'NetworkID':'other'}),
                              (self.server['NetworkSettings']['Networks'][self.network], {'IPAMConfig':None})]:
            with patch.dict(item, changes), self.assertRaises(resolver.Deferred):
                resolver.once(self.marker)
        self.live = b'nameserver 172.19.0.27\n' + self.live
        with self.assertRaisesRegex(resolver.Deferred, 'native-resolv-conf'):
            resolver.once(self.marker)
        self.assertFalse(self.mutations)
        self.assertFalse((self.marker.parent/'resolv.private').exists())

    def test_legacy_check_never_repairs_and_recovery_is_idempotent(self):
        self.legacy()
        with self.assertRaisesRegex(resolver.Deferred, 'legacy-drift'):
            resolver.once(self.marker, check=True)
        self.assertFalse((self.marker.parent/'resolv.private').exists())
        self.assertEqual(resolver.once(self.marker), 'legacy-restored')
        self.assertEqual(resolver.once(self.marker), 'legacy-verified')
        self.assertTrue(self.live.startswith(b'nameserver 172.19.0.45\nnameserver 127.0.0.11\n'))
        self.assertEqual(self.mutations, ['copy-resolver', 'bind-resolver'])

    def test_legacy_handoff_while_copying_stops_before_mount(self):
        self.legacy()
        for change in [lambda: self.server.update(Id='c'*64), lambda: self.entry['State'].update(Pid=1234),
                       lambda: self.entry.update(Id='d'*64), lambda: self.marker.write_text('{}')]:
            self.after_copy = change
            self.mutations.clear()
            with patch.dict(self.server), patch.dict(self.entry), patch.dict(self.entry['State']), self.assertRaises(resolver.Deferred):
                resolver.once(self.marker)
            self.assertEqual(self.mutations, ['copy-resolver'])
