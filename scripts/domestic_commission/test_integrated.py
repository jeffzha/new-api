import copy
import os
from pathlib import Path
import tempfile
import unittest

import integrated as release
import ops_route as route


NETWORK = '172.19.0.0/16'
SLOTS = ['tokenops-product-abc-blue', 'tokenops-product-abc-green']
PRIOR = 'tokenops-finance-22463f3ce-green'


def fixture():
    settings = dict(release.gateway_settings(NETWORK), OPS_GATEWAY_ID='gateway-production')
    return {'Id': 'a'*64, 'State': {'Status': 'running'}, 'HostConfig': {},
            'Config': {'Env': [k+'='+v for k, v in settings.items()]},
            'NetworkSettings': {'Networks': {'edge': {'IPAddress': '172.19.0.5'}}}}


class IntegratedTest(unittest.TestCase):
    def test_paired_routes_preserve_ordinary_traffic_and_require_exact_prior(self):
        ordinary = {'handle': [{'handler': 'reverse_proxy', 'upstreams': [{'dial': s+':8765'} for s in SLOTS]}]}
        host = {'match': [{'host': [route.HOST]}], 'handle': [{'handler': 'subroute', 'routes': [
            route.desk_route(route.TENANT, PRIOR), route.finance_route(route.TENANT, PRIOR), ordinary]}]}
        start = 'ops.nexus-reach.com {\n    handle {\n        reverse_proxy ordinary:8765\n    }\n}\n'
        other = 'example.net {\n    reverse_proxy other:80\n}\n'
        text = route.paired_caddyfile(start + other, route.TENANT, PRIOR)
        snapshot = copy.deepcopy(host)
        new_host, new_text = route.paired_routes(host, text, route.TENANT, PRIOR, SLOTS[0], SLOTS)
        self.assertEqual(host, snapshot)
        self.assertTrue(new_text.endswith(other))
        self.assertNotIn(PRIOR, new_text)
        self.assertEqual(new_text.count('lb_try_duration 0s'), 3)
        self.assertEqual(new_host['handle'][0]['routes'], [route.desk_route(route.TENANT, SLOTS[0]),
            route.finance_route(route.TENANT, SLOTS[0]), ordinary])
        self.assertEqual(route.paired_routes(new_host, new_text, route.TENANT, SLOTS[0], SLOTS[0], SLOTS), (new_host, new_text))
        for old, src, target in [(new_host, text, SLOTS[1]), (host, new_text, SLOTS[1]), (host, text, PRIOR),
                                 (host, text.replace('lb_try_duration 0s', 'lb_try_duration 5s'), SLOTS[1])]:
            with self.assertRaises(ValueError):
                route.paired_routes(old, src, route.TENANT, PRIOR, target, SLOTS)

    def test_domestic_only_no_new_switches_or_published_ports(self):
        settings = release.ops_settings(route.TENANT)
        self.assertFalse(any(k.endswith('_ENABLED') for k in settings))
        with self.assertRaises(ValueError):
            release.ops_settings('foreign')
        for network in ['0.0.0.0/0', '169.254.0.0/16', '172.19.0.0/24x', '8.8.8.0/24']:
            with self.assertRaises(ValueError):
                release.gateway_settings(network)
        for patch in [{'Id': 'b'*64}, {'State': {'Status': 'exited'}}, {'Config': {'Env': []}},
                      {'HostConfig': {'NetworkMode': 'host'}}, {'HostConfig': {'PortBindings': {'18443/tcp': [{}]}}}]:
            with self.assertRaises(ValueError):
                release.source_record(fixture() | patch, 'a'*64, 'edge', NETWORK, 1)

    @unittest.skipUnless(os.name == 'posix' and os.geteuid() == 0, 'Linux release file permissions')
    def test_source_probe_drift_and_forward_rollback(self):
        with tempfile.TemporaryDirectory() as folder:
            root = Path(folder)
            root.chmod(0o750)
            node = fixture()
            current = root / 'current'
            def probe(node_id, endpoint):
                self.assertEqual(node['Id'], node_id)
                self.assertEqual('https://' + node['NetworkSettings']['Networks']['edge']['IPAddress'] + ':18443', endpoint)
                return {'source_ready': True, 'tenant': route.TENANT, 'gateway': release.GATEWAY}
            def switch(expected, apply=True, check=probe):
                return release.switch_source(root, expected, node, node['Id'], 'edge', NETWORK, check, apply=apply)
            preview = switch(None, False)
            self.assertFalse(current.exists())
            self.assertEqual(switch(None), preview)
            self.assertEqual(current.stat().st_mode & 0o777, 0o640)
            node['Id'] = 'b'*64
            node['NetworkSettings']['Networks']['edge']['IPAddress'] = '172.19.0.8'
            with self.assertRaises(ValueError):
                switch(preview, check=lambda *_: {})
            self.assertEqual(current.read_bytes(), preview)
            with current.open('rb') as old:
                second = switch(preview)
                self.assertEqual(old.read(), preview)
            self.assertEqual(current.read_bytes(), second)
            with self.assertRaises(ValueError):
                switch(preview)
            node = fixture()
            self.assertEqual(switch(second), preview.replace(b' 1 ', b' 3 '))


if __name__ == '__main__':
    unittest.main()
