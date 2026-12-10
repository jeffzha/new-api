"""Safety checks for operating a recorded, immutable DNS traffic pool."""
import hashlib
import io
import json
from pathlib import Path
import sys
import tempfile
import unittest
from unittest.mock import patch

import gateway_private_dns as cli
import gateway_snapshot_drain as drain


class ReleaseGateTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        (self.root / 'releases').mkdir()
        (self.root / 'dns').mkdir()
        (self.root / 'dns/hosts').write_text('old-hosts\n')
        (self.root / 'dns/weights').write_text('old-weights')
        self.cfg = b'{"fixed":true}'
        self.nodes = {}
        self.marker = {'mode':'private-dns','network':'edge','caddy':'edge','caddyId':'edge-id',
                       'caddyConfigSha256':hashlib.sha256(self.cfg).hexdigest(), 'dns':'resolver',
                       'blue':'blue','green':'green','fallback':'old','dnsConfig':str(self.root/'dns'),'prepared':{}}
        self.nodes['edge'] = {'Id':'edge-id'}
        self.nodes['resolver'] = {'State':{'Running':True}}
        for n,ip in (('blue','10.0.0.1'),('green','10.0.0.2'),('old','10.0.0.3')):
            self.nodes[n]={'Id':n+'-id','Image':'image','State':{'Health':{'Status':'healthy'}},
                           'NetworkSettings':{'Networks':{'edge':{'IPAddress':ip}}}}
            if n=='old':continue
            receipt=self.root/(n+'.json');receipt.write_text('{"ready":true}')
            self.marker['prepared'][n]={'containerId':n+'-id','imageId':'image','assetsReceipt':str(receipt),'indexesReceipt':str(receipt)}
        self.path=self.root/'releases/gateway-routing-mode.json'

    def invoke(self,*args):
        self.path.write_text(json.dumps(self.marker))
        with patch.object(sys,'argv',['test','--marker',str(self.path),*args]), \
             patch.object(cli,'inspect',side_effect=lambda n:self.nodes[n]), \
             patch.object(cli,'docker',return_value=self.cfg):
            cli.main()

    def test_idle_unhealthy_slot_can_be_removed_but_not_added(self):
        self.nodes['green']['State']['Health']['Status']='unhealthy'
        with self.assertRaisesRegex(ValueError,'health check'):self.invoke('split','--green-percent','5')
        self.assertEqual((self.root/'dns/hosts').read_text(),'old-hosts\n')
        self.invoke('split','--green-percent','0')
        self.assertNotIn('10.0.0.2',(self.root/'dns/hosts').read_text())

    def test_new_container_at_same_name_cannot_reuse_old_preparation(self):
        self.nodes['green']['Id']='replacement'
        with self.assertRaisesRegex(ValueError,'identity'):self.invoke('split','--green-percent','50')
        self.assertEqual((self.root/'dns/hosts').read_text(),'old-hosts\n')

    def test_unready_receipt_blocks_positive_traffic(self):
        (self.root/'green.json').write_text('{"ready":false}')
        with self.assertRaisesRegex(ValueError,'not ready'):self.invoke('split','--green-percent','100')
        self.assertEqual((self.root/'dns/hosts').read_text(),'old-hosts\n')

    def test_concurrent_ingress_change_blocks_update(self):
        self.marker['caddyConfigSha256']='wrong'
        with self.assertRaisesRegex(ValueError,'configuration changed'):self.invoke('rollback')
        self.assertEqual((self.root/'dns/hosts').read_text(),'old-hosts\n')

    def test_both_new_slots_and_old_recovery_preserve_fixed_ingress(self):
        self.invoke('split','--green-percent','50')
        self.assertIn('10.0.0.1 new-api',(self.root/'dns/hosts').read_text())
        self.assertIn('10.0.0.2 new-api',(self.root/'dns/hosts').read_text())
        self.invoke('rollback')
        self.assertEqual((self.root/'dns/hosts').read_text(),'10.0.0.3 new-api\n10.0.0.3 new-api-green\nold-hosts\n')

    def test_cutover_and_rollback_preserve_other_regional_services(self):
        (self.root/'dns/hosts').write_text('10.0.0.7 agency-hub\n10.0.0.8 new-api-project-uac\n10.0.0.9 new-api alias-kept\n')
        for args in [('split','--green-percent','50'), ('rollback',)]:
            self.invoke(*args)
            hosts = (self.root/'dns/hosts').read_text()
            self.assertIn('10.0.0.7 agency-hub\n', hosts)
            self.assertIn('10.0.0.8 new-api-project-uac\n', hosts)
            self.assertIn('10.0.0.9 alias-kept\n', hosts)
            self.assertNotIn('10.0.0.9 new-api', hosts)

    def test_current_receipt_wins_over_stale_original_pool(self):
        self.marker['preparedGreen'] = dict(self.marker['prepared']['green'], container='green')
        self.marker['prepared']['green']['containerId'] = 'stale'
        self.invoke('split','--green-percent','100')
        self.assertIn('10.0.0.2 new-api', (self.root/'dns/hosts').read_text())

    def test_snapshot_executor_selects_only_current_verified_regional_slots(self):
        self.marker.update(revision='current', snapshotSite='gateway-production')
        for color in ('blue','green'):
            node = self.nodes[color]
            node['Id'] = ('a' if color=='blue' else 'b') * 64
            node['State']['Running'] = True
            node['Config'] = {'Env':['OPS_GATEWAY_ID=gateway-production','OPS_DISTRIBUTOR_EVENTS_ENABLED=true']}
            self.marker['prepared'][color]['containerId'] = node['Id']
            (self.root/(color+'.json')).write_text('{"ready":true,"revision":"current"}')
        with patch.object(drain, 'inspect', side_effect=lambda n:self.nodes[n]):
            self.assertEqual(drain.executor(self.marker), 'a'*64)
            self.nodes['blue']['Id'] = 'replacement'
            self.assertEqual(drain.executor(self.marker), 'b'*64)
            self.nodes['green']['Config']['Env'][0] = 'OPS_GATEWAY_ID=another-region'
            with self.assertRaisesRegex(ValueError, 'No verified'): drain.executor(self.marker)

    def test_resource_guard_defers_without_starting_an_executor(self):
        for cpu, full in [(75,False),(85,False),(20,True)]:
            counter = iter([(0,0),(100,100-cpu)])
            with patch.object(drain.time,'sleep'), patch.object(drain.subprocess,'Popen') as start:
                result = drain.run_once([], read=lambda:next(counter), disk=lambda:full)
                self.assertEqual(result['status'], 'admission-deferred')
                start.assert_not_called()

    def test_running_snapshot_executor_is_canceled_at_hard_cpu_or_disk_limit(self):
        for hard_cpu, full in [(85, False), (20, True)]:
            counters = [(i*100, i*80) for i in range(6)]
            counters.append((600, 400+(100-hard_cpu)))
            values = iter(counters)
            disks = iter([False]*5+[full])
            process = unittest.mock.Mock()
            process.stdin = io.BytesIO()
            process.stdout = io.BytesIO(b'snapshot_events_emitted=0\n')
            process.poll.return_value = None
            process.returncode = 0
            with patch.object(drain.time,'sleep'), patch.object(drain.subprocess,'Popen',return_value=process):
                result = drain.run_once([], read=lambda:next(values), disk=lambda:next(disks), due_probe=lambda:True)
            self.assertEqual(result['status'], 'hard-limit-or-timeout')
            self.assertTrue(process.stdin.closed)
            process.wait.assert_called_once_with(2)

    def test_internal_listener_preserves_existing_routes_and_streaming_without_post_retries(self):
        proxy = {'handler':'reverse_proxy', 'upstreams':[{'dial':'new-api:3000'},{'dial':'new-api-green:3000'}],
                 'stream_close_delay':300000000000, 'transport':{'protocol':'http'},
                 'load_balancing':{'selection_policy':{'policy':'weighted_round_robin','weights':[100,0]},'try_duration':5000000000}}
        config = {'apps':{'http':{'servers':{'public':{'listen':[':443'],'routes':[{'handle':[proxy]}]}}}}}
        wanted = cli.internal_listener(config, ['172.19.0.9','172.26.0.2'], resolver='172.19.0.45')
        self.assertEqual(wanted['apps']['http']['servers']['public'],config['apps']['http']['servers']['public'])
        internal = wanted['apps']['http']['servers']['gateway_internal']
        self.assertEqual(internal['listen'], ['172.19.0.9:3000','172.26.0.2:3000'])
        self.assertEqual(internal['routes'][0]['handle'][0]['stream_close_delay'],300000000000)
        self.assertNotIn('try_duration',internal['routes'][0]['handle'][0]['load_balancing'])
        self.assertEqual(internal['routes'][0]['handle'][0]['transport']['resolver'],
                         {'addresses':['172.19.0.45:53']})
        for address in ['0.0.0.0','47.97.97.89','127.0.0.1']:
            with self.assertRaises(ValueError):cli.internal_listener(config,[address])
            with self.assertRaises(ValueError):cli.internal_listener(config,['172.19.0.9'],resolver=address)


if __name__=='__main__':unittest.main()
