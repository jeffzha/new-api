from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

import gateway_primary_recovery as r


class Recovery(unittest.TestCase):
    def fixture(self, candidate=False):
        old, new = r.j.fleet.OUTBOX_PAIR[0], r.j.fleet.RETAIL
        rev = new if candidate else old
        roles = r.j.fleet.SLOTS if candidate else r.ROLES
        networks = {key: dict(Id=key, Name=key, Driver='bridge', Scope='local', Containers={},
                             IPAM=dict(Config=[dict(Subnet=f'10.{i}.0.0/16', Gateway=f'10.{i}.0.1')]))
                    for i, key in enumerate((r.EDGE, r.BACK))}
        nodes, slots = {}, {}
        for i, role in enumerate(roles, 2):
            name, cid = r._name(role, rev), str(i)*64
            net = {}
            for b, (key, nw) in enumerate(networks.items()):
                ip = f'10.{b}.0.{i}'
                net[key] = dict(NetworkID=key, IPAddress=ip, IPAMConfig={'IPv4Address': ip} if candidate else None)
                nw['Containers'][cid] = dict(Name=name, IPv4Address=ip+'/16')
            image = 'sha256:'+'0'*64
            slots[role] = dict(container=name, containerId=cid, imageId=image, address=net[r.EDGE]['IPAddress'],
                               revision=rev, readyForTraffic=True)
            nodes[name] = dict(Name='/'+name, Id=cid, Image=image, RestartCount=0,
                               Config=dict(Image=image, Labels={'org.opencontainers.image.revision': rev},
                                           Env=['OPS_PUSH_RELEASE_OWNER='+name]),
                               HostConfig=dict(Privileged=False, AutoRemove=False, PublishAllPorts=False,
                                               NetworkMode=r.BACK, Mounts=[dict(Type='volume', Target='/data', Source='original')],
                                               RestartPolicy=dict(Name='unless-stopped', MaximumRetryCount=0)),
                               NetworkSettings=dict(Networks=net), State=dict(Pid=i, Running=True, Paused=False,
                               Restarting=False, Health=dict(Status='healthy')), Path='/new-api' if i<5 else '/agency-hub',
                               Mounts=[dict(Destination='/data', Name='original', Type='volume', RW=True)])
        self.record = dict(site='gateway-production', network=r.EDGE, slots=slots, refundFix=r.j.fleet.FIX,
                           reserveRoute=r._name('fallback', rev))
        self.nodes = nodes
        self.networks = networks
        self.blue = nodes[r._name('blue', rev)]
        self.kw = dict(scanner=r._name('blue', old), background=r._name('blue', old), candidate=candidate,
                       bridge_ids={key: '7'*64 for key in ('deliver', 'binding-watch', 'project', 'review')})
        self.pin()

    def pin(self):
        self.kw['pins'] = {k: [n['Image'], n['Id'], r.j._sha(r._encode(n['Config'])),
                               r.j._sha(r._encode(n['HostConfig']))] for k, n in self.nodes.items()}

    def read(self):
        return r.inventory(self.record, self.nodes, self.networks, **self.kw)

    def test_private_file_rejects_lost_ack_and_reuse(self):
        self.fixture()
        with tempfile.TemporaryDirectory() as folder, patch.object(r.j, '_locks'):
            path = Path(folder)
            expected = self.read()
            self.assertEqual(expected[self.kw['scanner']]['createPayload']['NetworkingConfig']['EndpointsConfig']
                             [r.EDGE]['IPAMConfig']['IPv4Address'], '10.0.0.2')
            saved = r.seal(path, expected, handles=(), observe=self.read)
            self.assertEqual(r.j.fleet.read_record(path/'recreation.private.json', saved), expected)
            with self.assertRaises(FileExistsError):
                r.seal(path, expected, handles=(), observe=self.read)
        with tempfile.TemporaryDirectory() as folder, patch.object(r.j, '_locks'):
            with self.assertRaisesRegex(ValueError, 'unconfirmed'):
                r.seal(Path(folder), expected, handles=(), observe=iter([expected, {}]).__next__)

    def test_dynamic_new_address_and_nonpersistent_process_rejected(self):
        self.fixture(True)
        self.assertEqual(len(self.read()), 3)
        self.blue['NetworkSettings']['Networks'][r.EDGE]['IPAMConfig'] = None
        with self.assertRaisesRegex(ValueError, 'address'):
            self.read()
        self.fixture(True)
        self.blue['HostConfig']['RestartPolicy']['Name'] = 'no'
        self.pin()
        with self.assertRaisesRegex(ValueError, 'instance'):
            self.read()

    def test_role_or_volume_drift(self):
        self.fixture()
        self.kw['bridge_ids']['review'] = '0'*64
        with self.assertRaisesRegex(ValueError, 'Hub'):
            self.read()
        self.fixture()
        self.nodes[r._name('green', r.j.fleet.OUTBOX_PAIR[0])]['Config']['Env'] = self.blue['Config']['Env'][:]
        self.pin()
        with self.assertRaisesRegex(ValueError, 'scanner'):
            self.read()
        self.fixture()
        self.blue['Mounts'][0]['Name'] = 'new-empty-volume'
        with self.assertRaisesRegex(ValueError, 'mount'):
            self.read()
        self.fixture()
        self.blue['Config']['Env'].append('TOKEN=invalid')
        with self.assertRaisesRegex(ValueError, 'instance'):
            self.read()

    def test_wrong_network_owner_or_old_slot(self):
        self.fixture()
        self.networks[r.EDGE]['Containers'][self.blue['Id']]['Name'] = 'other'
        with self.assertRaisesRegex(ValueError, 'address'):
            self.read()
        self.fixture()
        self.record['slots']['blue']['containerId'] = '4'*64
        with self.assertRaisesRegex(ValueError, 'route'):
            self.read()
