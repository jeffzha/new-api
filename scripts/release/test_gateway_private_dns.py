"""Safety checks for operating a recorded, immutable DNS traffic pool."""
import hashlib
import json
from pathlib import Path
import sys
import tempfile
import unittest
from unittest.mock import patch

import gateway_private_dns as cli
import gateway_caddy_recovery as recovery
import gateway_capture_plan as capture


class ReleaseGateTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        (self.root / 'releases').mkdir()
        (self.root / 'dns').mkdir()
        self.old_hosts = '10.0.0.3 new-api keep-ops # shared line\n10.0.0.4 api-docs\n'
        self.old_weights = 'new-api\n10.0.0.3 100\n'
        (self.root / 'dns/hosts').write_text(self.old_hosts)
        (self.root / 'dns/weights').write_text(self.old_weights)
        self.cfg = b'{"fixed":true}'
        self.nodes = {}
        self.startup_file = self.root / 'Caddyfile'
        self.startup_file.write_bytes(b'fixture')
        self.marker = {'mode':'private-dns','network':'edge','caddy':'edge','caddyId':'edge-id',
                       'caddyConfigSha256':hashlib.sha256(self.cfg).hexdigest(), 'dns':'resolver',
                       'blue':'blue','green':'green','fallback':'old','dnsConfig':str(self.root/'dns'),'prepared':{}}
        self.nodes['edge'] = {'Id':'edge-id', 'Path':'caddy',
                              'Args':['run','--config','/etc/caddy/Caddyfile'],
                              'Mounts':[{'Type':'bind','Source':str(self.startup_file),
                                         'Destination':'/etc/caddy/Caddyfile'}]}
        self.nodes['resolver'] = {'State':{'Running':True}}
        for n,ip in (('blue','10.0.0.1'),('green','10.0.0.2'),('old','10.0.0.3')):
            self.nodes[n]={'Id':n+'-id','Image':'image','State':{'Running':True,'Health':{'Status':'healthy'}},
                           'NetworkSettings':{'Networks':{'edge':{'IPAddress':ip}}}}
            if n=='old':continue
            receipt=self.root/(n+'.json');receipt.write_text('{"ready":true}')
            self.marker['prepared'][n]={'containerId':n+'-id','imageId':'image','assetsReceipt':str(receipt),'indexesReceipt':str(receipt)}
        self.path=self.root/'releases/gateway-routing-mode.json'

    def invoke(self,*args, startup=None, mounted=b'fixture'):
        self.path.write_text(json.dumps(self.marker))
        responses = [self.cfg]
        if startup is not None:
            if '--resume' not in self.nodes['edge']['Args']:
                responses.append(mounted)
            responses.append(startup)
        with patch.object(sys,'argv',['test','--marker',str(self.path),*args]), \
             patch.object(cli,'inspect',side_effect=lambda n:self.nodes[n]), \
             patch.object(cli,'docker',side_effect=responses) as docker:
            cli.main()
        return docker.call_args_list

    def test_idle_unhealthy_slot_can_be_removed_but_not_added(self):
        self.nodes['green']['State']['Health']['Status']='unhealthy'
        with self.assertRaisesRegex(ValueError,'health check'):self.invoke('split','--green-percent','5')
        self.assertEqual((self.root/'dns/hosts').read_text(),self.old_hosts)
        self.invoke('split','--green-percent','0')
        self.assertNotIn('10.0.0.2',(self.root/'dns/hosts').read_text())

    def test_new_container_at_same_name_cannot_reuse_old_preparation(self):
        self.nodes['green']['Id']='replacement'
        with self.assertRaisesRegex(ValueError,'identity'):self.invoke('split','--green-percent','50')
        self.assertEqual((self.root/'dns/hosts').read_text(),self.old_hosts)

    def test_unready_receipt_blocks_positive_traffic(self):
        (self.root/'green.json').write_text('{"ready":false}')
        with self.assertRaisesRegex(ValueError,'not ready'):self.invoke('split','--green-percent','100')
        self.assertEqual((self.root/'dns/hosts').read_text(),self.old_hosts)

    def test_concurrent_ingress_change_blocks_update(self):
        self.marker['caddyConfigSha256']='wrong'
        with self.assertRaisesRegex(ValueError,'configuration changed'):self.invoke('rollback')
        self.assertEqual((self.root/'dns/hosts').read_text(),self.old_hosts)

    def test_both_new_slots_and_old_recovery_preserve_fixed_ingress(self):
        self.invoke('split','--green-percent','50')
        self.assertIn('10.0.0.1 new-api',(self.root/'dns/hosts').read_text())
        self.assertIn('10.0.0.2 new-api',(self.root/'dns/hosts').read_text())
        self.assertIn('10.0.0.3 keep-ops # shared line\n10.0.0.4 api-docs\n',(self.root/'dns/hosts').read_text())
        self.invoke('rollback')
        self.assertEqual((self.root/'dns/hosts').read_text(),
                         '10.0.0.3 new-api\n10.0.0.3 new-api-green\n10.0.0.3 keep-ops # shared line\n10.0.0.4 api-docs\n')
        self.assertEqual((self.root/'dns/weights').read_text(),self.old_weights)

    def test_unrelated_weights_block_pool_replacement(self):
        custom = self.old_weights + 'other-service\n10.0.0.4 100\n'
        (self.root/'dns/weights').write_text(custom)
        with self.assertRaisesRegex(ValueError,'Unexpected DNS weights'):
            self.invoke('split','--green-percent','5')
        self.assertEqual((self.root/'dns/hosts').read_text(),self.old_hosts)
        self.assertEqual((self.root/'dns/weights').read_text(),custom)

    def test_failed_hosts_write_restores_previous_weights(self):
        original = cli.atomic

        def fail_hosts(path, text):
            if path.name == 'hosts':
                raise OSError('hosts replacement failed')
            original(path, text)

        with patch.object(cli,'atomic',side_effect=fail_hosts):
            with self.assertRaisesRegex(OSError,'hosts replacement failed'):
                self.invoke('split','--green-percent','5')
        self.assertEqual((self.root/'dns/hosts').read_text(),self.old_hosts)
        self.assertEqual((self.root/'dns/weights').read_text(),self.old_weights)

    def test_recovery_checks_live_startup_and_fixed_addresses_without_changing_traffic(self):
        for name in ('blue', 'green'):
            node = self.nodes[name]
            endpoint = node['NetworkSettings']['Networks']['edge']
            node['HostConfig'] = {'RestartPolicy': {'Name': 'unless-stopped'}}
            endpoint['IPAMConfig'] = {'IPv4Address': endpoint['IPAddress']}

        with self.assertRaisesRegex(ValueError, 'host path and running mount differ'):
            self.invoke('split', '--green-percent', '50', '--require-recovery',
                        startup=self.cfg, mounted=b'older inode')
        with self.assertRaisesRegex(ValueError, 'cold-start configuration differs'):
            self.invoke('verify-recovery', startup=b'{"stale":true}')
        with self.assertRaisesRegex(ValueError, 'cold-start configuration differs'):
            self.invoke('split', '--green-percent', '50', '--require-recovery', startup=b'{"stale":true}')
        calls = self.invoke('verify-recovery', startup=self.cfg)
        self.assertIn('adapt', calls[-1].args)

        caddy = self.nodes['edge']
        caddy['Args'].append('--resume')
        caddy['Config'] = {'Env': ['XDG_CONFIG_HOME=/config']}
        calls = self.invoke('verify-recovery', startup=self.cfg)
        self.assertEqual(calls[-1].args[-2:], ('cat', '/config/caddy/autosave.json'))
        caddy['Config']['Env'] = ['XDG_CONFIG_HOME=/tmp/other']
        with self.assertRaisesRegex(ValueError, 'autosave location'):
            self.invoke('verify-recovery', startup=self.cfg)

        caddy['Args'].pop()
        self.nodes['green']['NetworkSettings']['Networks']['edge']['IPAMConfig'] = None
        with self.assertRaisesRegex(ValueError, 'fixed edge IPv4 address'):
            self.invoke('verify-recovery', startup=self.cfg)
        with self.assertRaisesRegex(ValueError, 'fixed edge IPv4 address'):
            self.invoke('split', '--green-percent', '50', '--require-recovery', startup=self.cfg)
        self.assertEqual((self.root/'dns/hosts').read_text(), self.old_hosts)
        self.assertEqual((self.root/'dns/weights').read_text(), self.old_weights)

    def test_restart_recovery_requires_an_applied_proof_and_rechecks_the_new_live_config(self):
        self.marker['caddy'] = recovery.CADDY
        self.nodes[recovery.CADDY] = self.nodes['edge']
        path = self.root / 'recovered.json'
        self.marker['caddyStartupRecoveryReceipt'] = str(path)
        path.write_text(json.dumps({'startupWritten': False, 'activeSha256': self.marker['caddyConfigSha256']}))
        self.cfg = b'{"recovered":true}'
        with patch.object(recovery, 'verify_persisted') as check:
            with self.assertRaisesRegex(ValueError, 'has not been applied'):
                self.invoke('rollback')
            check.assert_not_called()
            path.write_text(json.dumps({'startupWritten': True, 'activeSha256': self.marker['caddyConfigSha256']}))
            check.side_effect = ValueError('Live ingress differs')
            with self.assertRaisesRegex(ValueError, 'Live ingress differs'):
                self.invoke('rollback')
        self.assertEqual((self.root/'dns/hosts').read_text(), self.old_hosts)
        self.assertEqual((self.root/'dns/weights').read_text(), self.old_weights)

    def test_record_recovery_only_updates_the_marker_for_its_recorded_pool(self):
        self.marker['caddy'] = recovery.CADDY
        self.nodes[recovery.CADDY] = self.nodes['edge']
        self.path = self.root / 'deploy/releases/gateway-routing-mode.json'
        self.path.parent.mkdir(parents=True)
        (self.path.parent.parent / '.ops-blue-green.lock').touch()
        self.path.touch(mode=0o600)
        original = json.dumps(self.marker).encode()
        digest = hashlib.sha256(original).hexdigest()
        (self.root/'dns/hosts').write_text('10.0.0.1 new-api\n10.0.0.2 new-api\n10.0.0.2 new-api-green\n10.0.0.4 api-docs\n')
        hosts = (self.root/'dns/hosts').read_bytes()
        weights = 'new-api\n10.0.0.1 50\n10.0.0.2 50\n'
        (self.root/'dns/weights').write_text(weights)
        receipt = self.root/'releases/ready.json'
        self.cfg = b'{"current":true}'
        active_digest = hashlib.sha256(self.cfg).hexdigest()
        receipt.write_text(json.dumps({'startupWritten': True, 'activeSha256': active_digest}))
        receipt.chmod(0o600)
        with patch.object(recovery, 'verify_persisted'), patch.object(recovery, 'check_headroom', return_value=10.0):
            args = ('record-recovery', '--receipt', str(receipt), '--expect-marker-sha256', digest)
            self.invoke(*args)
            self.assertEqual(self.path.read_bytes(), original)
            (self.root/'dns/weights').write_text(self.old_weights)
            with self.assertRaisesRegex(ValueError, 'recorded old pool'):
                self.invoke(*args, '--apply')
            self.assertEqual(self.path.read_bytes(), original)
            (self.root/'dns/weights').write_text(weights)
            self.invoke(*args, '--apply')
        expected = {**self.marker, 'caddyConfigSha256': active_digest, 'caddyStartupRecoveryReceipt': str(receipt)}
        self.assertEqual(json.loads(self.path.read_bytes()), expected)
        self.assertEqual((self.root/'releases'/f'gateway-routing-mode.{digest}.before.json').read_bytes(), original)
        self.assertEqual((self.root/'dns/hosts').read_bytes(), hosts)
        self.assertEqual((self.root/'dns/weights').read_text(), weights)

    def test_applied_fixed_startup_proof_is_rechecked_after_restart(self):
        import gateway_explicit_resolver_plan as fixed

        self.marker['caddy'] = recovery.CADDY
        self.nodes[recovery.CADDY] = self.nodes['edge']
        path = self.root / 'fixed-recovered.json'
        self.marker['fixedResolverStartupReceipt'] = str(path)
        path.write_text(json.dumps({'startupWritten': False}))
        self.cfg = b'{"recovered":true}'
        with patch.object(fixed, 'verify_startup_resolver') as verify:
            with self.assertRaisesRegex(ValueError, 'was not applied'):
                self.invoke('verify-recovery')
            verify.assert_not_called()
            path.write_text(json.dumps({'startupWritten': True}))
            verify.side_effect = ValueError('Persistent resolver drift')
            with self.assertRaisesRegex(ValueError, 'Persistent resolver drift'):
                self.invoke('verify-recovery')
            verify.assert_called_once()
        self.assertEqual((self.root/'dns/hosts').read_text(), self.old_hosts)
        self.assertEqual((self.root/'dns/weights').read_text(), self.old_weights)

    def test_plan_requires_both_proxies_to_resolve_through_the_fixed_live_pool(self):
        def route(host, resolver):
            return {'match': [{'host': [host]}], 'handle': [{'handler': 'reverse_proxy',
                     'upstreams': [{'dial': 'new-api:3000'}, {'dial': 'new-api-green:3000'}],
                     'transport': {'resolver': {'addresses': [resolver]}}, 'stream_close_delay': 300_000_000_000}]}

        ip = '172.19.0.45'
        routes = [route('gateway.nexus-reach.com', ip + ':53'), route('47.97.97.89', ip + ':53')]
        config = {'apps': {'http': {'servers': {'s': {'routes': routes,
                  'unrelatedModule': {'match': ['status', 'header']}}}}}}
        marker = {'dns': 'resolver', 'dnsConfig': '/opt/example/dns', 'caddy': 'edge'}
        node = {'State': {'Running': True}, 'HostConfig': {'RestartPolicy': {'Name': 'unless-stopped'}},
                'Mounts': [{'Source': marker['dnsConfig'], 'Destination': '/config', 'RW': False, 'Type': 'bind'}],
                'NetworkSettings': {'Networks': {capture.EDGE: {'IPAddress': ip, 'IPAMConfig': {'IPv4Address': ip}}}}}
        reply = f'Server: {ip}\nAddress: {ip}:53\nName: new-api\nAddress: {capture.OLD[0]}\nAddress: {capture.OLD[1]}\n'
        with patch.object(capture, 'inspect', return_value=node), patch.object(capture, 'docker', return_value=reply.encode()):
            self.assertEqual(capture.check_fixed_resolver(marker, json.dumps(config), capture.pool(0)), ip)
            routes[1]['handle'][0]['transport'] = {}
            with self.assertRaisesRegex(ValueError, 'explicitly use'):
                capture.check_fixed_resolver(marker, json.dumps(config), capture.pool(0))
            routes[1] = route('47.97.97.89', ip + ':53')
            node['NetworkSettings']['Networks'][capture.EDGE]['IPAMConfig'] = None
            with self.assertRaisesRegex(ValueError, 'not a fixed'):
                capture.check_fixed_resolver(marker, json.dumps(config), capture.pool(0))
            node['NetworkSettings']['Networks'][capture.EDGE]['IPAMConfig'] = {'IPv4Address': ip}
            with self.assertRaisesRegex(ValueError, 'do not match'):
                capture.check_fixed_resolver(marker, json.dumps(config), capture.pool(100))
        self.assertEqual(capture.pool(5), [(capture.OLD[0], 47), (capture.OLD[1], 48),
                                          (capture.NEW[0], 3), (capture.NEW[1], 2)])
        self.assertEqual(capture.pool(100), [(ip, 50) for ip in capture.NEW])

    def test_rollout_does_not_progress_after_resource_or_public_probe_failure(self):
        import gateway_capture_rollout as rollout

        with patch.object(rollout, 'disk_live'), patch.object(rollout.time, 'sleep'), \
                patch.object(rollout, 'cpu_counter', side_effect=[(100, 30), (200, 40)]):
            evidence = {'stages': []}
            with self.assertRaisesRegex(ValueError, '85% host CPU'):
                rollout.wait_stage(5, 30, (), evidence, None, lambda: None)
            self.assertEqual(evidence['stages'][0]['cpuSamples'], [90.0])
        with self.assertRaisesRegex(ValueError, 'health or latency regressed'):
            rollout.validate_probes([(200, 50, rollout.NEW_VERSION), (503, 40, None)])


if __name__=='__main__':unittest.main()
