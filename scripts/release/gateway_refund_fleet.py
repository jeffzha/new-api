"""Domestic Gateway refund producers: verify the independently released routing pins.

This module cannot enroll a site, write routing files, or authorize money movement.
The protected record survives a rollback of the ordinary routing marker.
"""
import hashlib
import ipaddress
import json
import os
from pathlib import Path
import re
import stat

from gateway_commission_assets import _directory, _runtime


RECORD = 'domestic-refund-fleet.json'
FIX = '10ea488541f2e268270984638ea3ad911f72dbca'
SLOTS = ('blue', 'green', 'fallback')  # Hub calls the last producer standby.


def require(condition, reason):
    if not condition:
        raise ValueError('Refund fleet: ' + reason)


def read_record(path, expected):
    info = path.lstat()
    require(stat.S_ISREG(info.st_mode) and info.st_uid == os.geteuid()
            and not info.st_mode & 0o022 and info.st_nlink == 1
            and path.resolve(strict=True) == path and 0 < info.st_size <= 1 << 20,
            'untrusted record')
    raw = path.read_bytes()
    require(hashlib.sha256(raw).hexdigest() == expected, 'record digest mismatch')
    return json.loads(raw)


def load(marker_path, marker):
    path = marker_path.parent / RECORD
    require('refundFleetSha256' in marker, 'enrolled site cannot use an old marker')
    require(marker_path.name == 'gateway-routing-mode.json' and marker_path.resolve(strict=True) == marker_path
            and marker.get('snapshotSite') == 'gateway-production'
            and marker['network'] == 'new-api-seedance_edge', 'wrong marker or region')
    _directory(marker_path.parent)
    doc = read_record(path, marker.get('refundFleetSha256'))
    require(doc['refundFix'] == FIX and doc['site'] == marker['snapshotSite']
            and doc['network'] == marker['network'] and doc['dnsConfig'] == marker['dnsConfig']
            and doc['caddyId'] == marker['caddyId'] and doc['caddyConfigSha256'] == marker['caddyConfigSha256']
            and set(doc['slots']) == set(SLOTS), 'unapproved deployment')
    pins = [doc['slots'][role] for role in SLOTS]
    for field in ('container', 'containerId', 'address'):
        require(len({p[field] for p in pins}) == 3, 'duplicate ' + field)
    for role, pin in zip(SLOTS, pins):
        ip = ipaddress.IPv4Address(pin['address'])
        require(marker[role] == pin['container'] and pin['readyForTraffic'] is True
                and ip.is_private and not ip.is_loopback and not ip.is_unspecified
                and re.fullmatch('sha256:[a-f0-9]{64}', pin['imageId'])
                and re.fullmatch('[a-f0-9]{40}', pin['revision'])
                and all(re.fullmatch('[a-f0-9]{64}', pin[k]) for k in (
                    'containerId', 'binarySha256', 'manifest', 'assetsSha256', 'indexesSha256', 'argsSha256')),
                'unverified ' + role)
    require(doc['approvedRefundFleet'] == ','.join(p['revision'] + ':' + p['binarySha256'] for p in pins),
            'inconsistent Hub build pins')
    return doc


def resolver(doc, dns, root):
    _directory(root)
    mount, = [m for m in dns['Mounts'] if m['Destination'] == '/config']
    require(re.fullmatch('[a-f0-9]{64}', doc['dnsId']) and dns['Id'] == doc['dnsId']
            and mount['Source'] == str(root) and mount['RW'] is False and mount['Type'] == 'bind'
            and all((root / name).is_file() and not (root / name).is_symlink()
                    for name in ('hosts', 'weights', 'Corefile'))
            and hashlib.sha256((root / 'Corefile').read_bytes()).hexdigest() == doc['corefileSha256'],
            'unexpected resolver')


def reserve(doc, edge, node, docker):
    """The emergency and static routes can bypass both weighted DNS records."""
    alias = 'new-api-pricing-reserve'
    primary = doc['slots']['fallback']['address']
    shared = edge['NetworkSettings']['Networks']
    endpoints = node['NetworkSettings']['Networks']
    accepted = {primary}
    compat = 'cn-gateway-backup-compat'
    if compat in endpoints and compat in shared:
        accepted.add(endpoints[compat]['IPAddress'])
    for network in (doc['network'], compat):
        if network in shared and network in endpoints:
            require(shared[network]['NetworkID'] and shared[network]['NetworkID'] == endpoints[network]['NetworkID'],
                    'reserve network mismatch')
    require(doc['network'] in shared, 'entry detached')
    for entry in (Path(doc['dnsConfig']) / 'hosts', Path('/proc', str(edge['State']['Pid']), 'root/etc/hosts')):
        records = [line.partition('#')[0].lower().split() for line in entry.read_text().splitlines()]
        bound = [r[0] for r in records if alias in [v.rstrip('.') for v in r[1:]]]
        require(not bound or (len(bound) == 1 and bound[0] in accepted), 'stale reserve override')
    rows = docker('exec', edge['Id'], 'getent', 'hosts', alias).decode().splitlines()
    require(len(rows) == 1 and rows[0].split()[0] in accepted, 'reserve resolves outside prepared fallback')


def target(doc, role, node, candidate):
    pin = doc['slots'][role]
    args = json.dumps(node['Args'] or [], separators=(',', ':')).encode()
    require(node['Name'] == '/' + pin['container'] and node['State']['Running'] is True
            and node['Path'] == '/new-api' and hashlib.sha256(args).hexdigest() == pin['argsSha256']
            and node['Config']['Labels'].get('release.scope') == 'cn-refund-gateway'
            and node['NetworkSettings']['Networks'][doc['network']]['IPAddress'] == pin['address']
            and [v for v in node['Config']['Env'] if v.startswith('NODE_TYPE=')] == ['NODE_TYPE=slave']
            and [v for v in node['Config']['Env'] if v.startswith('OPS_GATEWAY_ID=')]
            == ['OPS_GATEWAY_ID=' + doc['site']], 'wrong running target')
    require(all(candidate[k] == pin[k] for k in ('containerId', 'imageId')), 'preparation identity changed')
    root = Path(pin['releaseDir'])
    _directory(root)
    require(not (root / 'preview-only.json').exists() and not (root / 'preview-only.json').is_symlink(),
            'preview-only package')
    receipt = read_record(Path(candidate['assetsReceipt']), pin['assetsSha256'])
    indexes = read_record(Path(candidate['indexesReceipt']), pin['indexesSha256'])
    require(indexes.get('ready') is True and indexes['revision'] == pin['revision']
            and indexes['site'] == doc['site'] and receipt.get('ready') is True
            and receipt['scope'] == 'domestic-static-assets-only'
            and all(receipt[k] == pin[k] for k in ('containerId', 'imageId', 'revision', 'binarySha256', 'manifest')),
            'incompatible receipts')
    start, _, pid, ticks, *_ = _runtime(node, pin, root)
    require((start, pid, ticks) == (receipt['startedAt'], receipt['processId'], receipt['processStartTicks']),
            'process changed after verification')
    return pin['address']
