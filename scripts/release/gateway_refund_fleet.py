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


LEGACY_RESERVE = 'new-api-pricing-reserve'
# Bind only the four reviewed domestic emergency / static destinations. This
# transformation produces an offline proposal, never a Caddy reload or a grant.
RESERVE_BASE = '563635a53b862daf6c04b3ff4ae815c24dc1160e6a4da63f8b951df58f9dfc7b'
OUTBOX_BASE = '458ac68de30900b3d24d560c08a4f2a1a5b5acafe107528d9d446a9140374f97'
OUTBOX_PAIR = ('7266dc24c6d73db3c627d0f7f6aa0d762ce51834', 'da1308232561cbf266d6e1653ffae2cf77de08e5')


RETAIL = '9a7d999d1a792ead371c2dc8a14746d39d32ff67'
RETAIL_ENTRY = '4895c5616be235e406e5eb93db880bd936b3f44d2b86560164559bdb60108b23'


SENDER = '74e411d7dd9829412d572d08bd45ee7ed4b31b6c'
REPORT = '5c14316c2b26d3474b8971d7f27c61e3eccb473d'
REPORT_ENTRY = '1e8211cc79940cb498af425cd9380992cd6d004c2f82adfb26111bca1b4a8256'
SENDER_ENTRY = '80c779ac05fd1bb7e8398f41e688001cefbab3614f359f9394ce6dcbf9864b6d'


def _reserve_name(pin):
    name = 'cn-gateway-' + pin['revision'][:9] + '-reserve'
    require(re.fullmatch('[0-9a-f]{40}', pin['revision']) and pin['container'] == name,
            'wrong versioned reserve name')
    return name


def _reserve_config(source, previous, replacement):
    body = json.dumps(source, sort_keys=True, separators=(',', ':'), ensure_ascii=False, allow_nan=False).encode()
    require(body.count(previous.encode()) == 4
            and replacement.encode() not in body, 'unreviewed reserve configuration')
    result = json.loads(body)
    intervals = []

    def visit(item):
        if isinstance(item, list):
            for child in item:
                visit(child)
        elif isinstance(item, dict):
            if item.get('upstreams') == [{'dial': previous + ':3000'}]:
                require(item.get('handler') == 'reverse_proxy' and 'dynamic_upstreams' not in item
                        and 'resolver' not in item.get('transport', {}), 'unexpected reserve proxy')
                intervals.append(item.get('health_checks', {}).get('active', {}).get('interval'))
                item['upstreams'] = [{'dial': replacement + ':3000'}]
            for child in item.values():
                visit(child)

    visit(result['apps']['http']['servers'])
    require(intervals.count(10_000_000_000) == intervals.count(None) == 2, 'missing reserve routes')
    return result


def reserve_proposal(source, pin):
    raw = json.dumps(source, sort_keys=True, separators=(',', ':'), ensure_ascii=False, allow_nan=False).encode()
    require(hashlib.sha256(raw).hexdigest() == RESERVE_BASE, 'unreviewed reserve baseline')
    return _reserve_config(source, LEGACY_RESERVE, _reserve_name(pin))


def outbox_entry_proposal(source, *, reverse=False, revision=None):
    """Propose destinations for a separate entry, never reload the serving edge.

    The domestic price pool and its generation-five finance routes are part of
    the pin. Only the four reserve proxies and four Hub pools can be changed.
    Reverse validates the entire reconstructed predecessor before returning.
    Neither direction checks D1/refund data compatibility or grants traffic.
    """
    require(type(reverse) is bool, 'missing transition direction')
    require(revision in (None, RETAIL, SENDER, REPORT), 'unknown paired entry version')
    pair = OUTBOX_PAIR if revision is None else (OUTBOX_PAIR[0], revision)
    old, new = pair[::-1] if reverse else pair

    def canonical(doc):
        return json.dumps(doc, sort_keys=True, separators=(',', ':'), ensure_ascii=False, allow_nan=False).encode()

    def pool(revision):
        return [{'dial': f'cn-agency-{revision[:9]}-state-{color}:3201'} for color in ('blue', 'green')]

    raw = canonical(source)
    require(reverse or hashlib.sha256(raw).hexdigest() == OUTBOX_BASE, 'unreviewed outbox routing baseline')
    result = _reserve_config(source, f'cn-gateway-{old[:9]}-reserve', f'cn-gateway-{new[:9]}-reserve')
    previous, following = pool(old), pool(new)
    require(all(raw.count(p['dial'].encode()) == 4 for p in previous)
            and all(p['dial'].encode() not in raw for p in following), 'mixed or incomplete Hub routing')
    changed = 0

    def visit(item):
        nonlocal changed
        if isinstance(item, list):
            for child in item:
                visit(child)
        elif isinstance(item, dict):
            if item.get('upstreams') == previous:
                require(item.get('handler') == 'reverse_proxy' and 'dynamic_upstreams' not in item
                        and item.get('load_balancing', {}).get('selection_policy') == {
                            'policy': 'weighted_round_robin', 'weights': [50, 50]}
                        and item.get('health_checks', {}).get('active', {}).get('interval') == 10_000_000_000
                        and item.get('stream_close_delay') == 300_000_000_000, 'unexpected Hub pool')
                item['upstreams'] = pool(new)
                changed += 1
            for child in item.values():
                visit(child)

    visit(result['apps']['http']['servers'])
    require(changed == 4 and (not reverse or hashlib.sha256(canonical(result)).hexdigest() == OUTBOX_BASE),
            'outbox entry does not round-trip to approved baseline')
    if revision is not None:
        require(hashlib.sha256(raw if reverse else canonical(result)).hexdigest() == {SENDER: SENDER_ENTRY, RETAIL: RETAIL_ENTRY, REPORT: REPORT_ENTRY}[revision],
                'unreviewed retail entry')
    return result


def reserve(doc, edge, node, docker, active):
    """The emergency and static routes can bypass both weighted DNS records."""
    alias = LEGACY_RESERVE
    pin = doc['slots']['fallback']
    primary = pin['address']
    versioned = 'reserveRoute' in doc
    if versioned:
        alias = _reserve_name(pin)
        require(doc['reserveRoute'] == alias and node['Id'] == pin['containerId']
                and node['State']['Health']['Status'] == 'healthy' and node['RestartCount'] == 0,
                'unhealthy or unbound reserve')
        config = json.loads(active)
        root = Path('/proc', str(edge['State']['Pid']), 'root')
        saved = root / 'config/caddy/autosave.json'
        mounts = [m for m in edge['Mounts'] if m['Destination'] == '/etc/caddy'
                  or m['Destination'].startswith('/etc/caddy/')]
        require(len(mounts) == 1 and mounts[0]['Destination'] == '/etc/caddy' and not mounts[0]['RW']
                and mounts[0]['Type'] == 'bind' and edge['Args'] == ['run', '--config', '/etc/caddy/entry.json'],
                'unverified reserve startup')
        startup = Path(mounts[0]['Source']) / 'entry.json'
        require(startup.resolve(strict=True) == startup and startup.samefile(root / 'etc/caddy/entry.json')
                and json.loads(startup.read_bytes()) == json.loads(saved.read_bytes()) == config,
                'reserve runtime and startup differ')
        _reserve_config(config, alias, LEGACY_RESERVE)
    else:
        require(not re.search(rb'cn-gateway-[0-9a-f]{9}-reserve', active), 'missing reserve binding')
    shared = edge['NetworkSettings']['Networks']
    endpoints = node['NetworkSettings']['Networks']
    accepted = {primary}
    compat = 'cn-gateway-backup-compat'
    if versioned:
        require(set(shared).intersection(endpoints) == {doc['network']}, 'ambiguous reserve network')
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
        require(not bound or (not versioned and len(bound) == 1 and bound[0] in accepted),
                'stale reserve override')
    rows = docker('exec', edge['Id'], 'getent', 'hosts', alias).decode().splitlines()
    require(len(rows) == 1 and rows[0].split()[0] in accepted, 'reserve resolves outside prepared fallback')


def _command_role(role, node, proc, directory):
    """Verify the real process, not just the launch environment. No secrets in errors."""
    expected = {'NODE_NAME': node['Name'][1:], 'NODE_TYPE': 'slave', 'OPS_GATEWAY_ID': 'gateway-production',
                'AGENCY_COMMAND_WORKER_MODE': 'standby' if role == 'fallback' else 'owner'}
    if role != 'fallback':
        expected['GATEWAY_BACKGROUND_OWNER_FILE'] = '/run/gateway-background/owner'
    for env in (node['Config']['Env'], (proc / 'environ').read_bytes().decode('utf8', 'surrogateescape').split('\0')):
        for key, value in expected.items():
            require([e for e in env if e.startswith(key+'=')] == [key+'='+value], 'wrong command role')
    if role == 'fallback':
        return
    _directory(directory)
    mount, = [m for m in node['Mounts'] if m['Destination'] == '/run/gateway-background']
    require(mount['Source'] == str(directory) and mount['Type'] == 'bind' and mount['RW'] is False,
            'wrong command lock mount')
    for name in ('owner', 'agency-commands.lock'):
        file = directory / name
        info = file.lstat()
        require(stat.S_ISREG(info.st_mode) and info.st_uid == os.geteuid() and info.st_nlink == 1
                and not info.st_mode & 0o022 and file.samefile(proc / 'root/run/gateway-background' / name),
                'wrong regional command lock')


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
    if 'reserveRoute' in doc:
        _command_role(role, node, Path('/proc', str(pid)), Path('/opt/new-api/deploy/gateway-background'))
    require((start, pid, ticks) == (receipt['startedAt'], receipt['processId'], receipt['processStartTicks']),
            'process changed after verification')
    return pin['address']
