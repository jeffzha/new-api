"""One bounded domestic Gateway DNS canary under the existing release supervisor.

No enrollment, Caddy reload, backend handoff, task recovery or financial authority.
Both independently sealed fleets stay intact. Only the original resolver changes.
"""
import hashlib
import json
import os
from pathlib import Path
import stat
import time

import gateway_private_dns as dns
import gateway_refund_fleet as fleet
from gateway_commission_assets import _directory


DEPLOY = Path('/opt/new-api/deploy')
MARKER = DEPLOY / 'releases/gateway-routing-mode.json'
LOCKS = tuple(DEPLOY / ('.' + name + '.lock') for name in (
    'gateway-blue-green', 'ops-blue-green', 'agency-blue-green', 'ops-agency-release',
)) + (Path('/opt/new-api/releases/product-sync-20261208/.space-maintenance.lock'),)
BINARIES = ('244e4d65caa1da89f2ad44afe1f0495c2d838fba4163ee1447c68f5a33bf4ab0',
            'ea57cf9234c75b1f1f0ff4773249bc6c31e108df968160f0f6396c7e5ff0e6a4')
BASELINE = ('a0abe2b906538917eeeb7c15ed317dd5a7c4bd14ee1d3b2b5a52498cf7915298',
            '14696de7468c35092ef90d77427a0760e9fd0d74bca013b0fd988fc378847bc2',
            'a5c3c897a80856f9c6f492190915aca18e0622c504105130abd0221746d9719d')
CORE = '6b8ec2e25f38fb9a7b2c63a7007d5accaee07635f5f5a9ef7c4dca3e095e3ea8'


RETAIL_BINARY = 'c3d0d743feb8c30e30dc4fb43c41960bff12dc192f66cdf024e48ce5de1e0919'
RETAIL_ASSETS = 'd486d4f7ec9cae412a0bf55e18f4c455903e0b2594822f1edd6ef76007a1d872'
RETAIL_PASSIVE = '4c9f7c2ebe908c02dcd1a48b3f9e6c68b83d25147a8842994d2b2bb92a36c1d2'
RETAIL_INDEX = '3ede09dbc8bf64b206da07605e329a1925919fa48e2f92f671e2f0c8fe293070'


def _check(ok, why):
    if not ok:
        raise ValueError('Domestic DNS canary: ' + why)


def _sha(body):
    return hashlib.sha256(body).hexdigest()


def _locks(handles):
    # Check the kernel owner, not merely five open file objects. Never try to
    # reacquire a lost lock and continue under a potentially different owner.
    rows = [row.split() for row in Path('/proc/locks').read_text().splitlines()]
    _check(len(handles) == len(LOCKS), 'missing release locks')
    for path, handle in zip(LOCKS, handles):
        info = os.fstat(handle.fileno())
        key = '%02x:%02x:%d' % (os.major(info.st_dev), os.minor(info.st_dev), info.st_ino)
        _check(stat.S_ISREG(info.st_mode) and path.resolve(strict=True) == path
               and os.path.samestat(path.stat(), info) and info.st_nlink == 1
               and any(r[1:8] == ['FLOCK', 'ADVISORY', 'WRITE', str(os.getpid()), key, '0', 'EOF']
                       for r in rows), 'lost release lock')


def _enrolled(path, digest, index):
    marker = fleet.read_record(path, digest)
    record = dns.refund_record(path, marker)
    _check(type(index) is int and index in (0, 1, 2), 'unknown candidate group')
    revision = fleet.RETAIL if index == 2 else fleet.OUTBOX_PAIR[index]
    binary = RETAIL_BINARY if index == 2 else BINARIES[index]
    _check(record is not None and marker['mode'] == 'private-dns'
           and not marker.get('commissionAdmissionEnabled') and not marker.get('agencyCommissionAdmissionEnabled')
           and 'reserveRoute' in record
           and record['approvedRefundFleet'] == ','.join([revision + ':' + binary] * 3),
           'wrong fleet or financial admission')
    resolver = dns.inspect(marker['dns'])
    edge = dns.inspect(marker['caddy'])
    _check(resolver['State']['Running'] and edge['State']['Running'] and edge['Id'] == record['caddyId'],
           'edge or resolver changed')
    fleet.resolver(record, resolver, Path(record['dnsConfig']))
    active = dns.docker('exec', edge['Id'], 'curl', '-fsS', '--max-time', '5', 'http://127.0.0.1:2019/config/')
    _check(_sha(active.strip()) == record['caddyConfigSha256'], 'entry drift')
    if index == 0:
        canonical = json.dumps(json.loads(active), sort_keys=True, separators=(',', ':'), ensure_ascii=False).encode()
        _check(_sha(canonical) == fleet.OUTBOX_BASE and record['corefileSha256'] == CORE,
               'unreviewed public entry')
    else:
        _check(not edge['HostConfig']['PortBindings'] and not edge['HostConfig']['PublishAllPorts']
               and edge['HostConfig']['NetworkMode'] != 'host', 'candidate edge must be private')
    if index == 2:
        # A private peer must not acquire certificates. Re-derive the exact
        # production routes from the separately pinned, still-serving listener.
        live = fleet.read_record(MARKER, BASELINE[0])
        current = dns.inspect(live['caddy'])
        _check(current['Id'] == live['caddyId'] != edge['Id'] and current['State']['Running'],
               'original entry lost')
        original = dns.docker('exec', current['Id'], 'curl', '-fsS', '--max-time', '5',
                              'http://127.0.0.1:2019/config/').strip()
        _check(_sha(original) == live['caddyConfigSha256'], 'original entry changed')
        _retail_passive(json.loads(original), json.loads(active), edge)
    for role in fleet.SLOTS:
        if index == 2:
            _retail_receipts(record['slots'][role], dns.preparation(marker, role))
        node = dns.inspect(marker[role])
        prep = dns.preparation(marker, role)
        _check(dns.prepared(marker, node, prep) == fleet.target(record, role, node, prep), 'slot drift')
        if role == 'fallback':
            fleet.reserve(record, edge, node, dns.docker, active)
    _check(fleet.read_record(path, digest) == marker and dns.refund_record(path, marker) == record,
           'enrollment changed')
    return record


def _retail_passive(original, active, edge):
    expected = fleet.outbox_entry_proposal(original, revision=fleet.RETAIL)
    _check(fleet.outbox_entry_proposal(expected, reverse=True, revision=fleet.RETAIL) == original,
           'non-reversible retail routes')
    servers = expected['apps']['http']['servers']
    _check(set(servers) == {'srv0', 'srv1'} and set(expected['apps']['tls']) == {'automation'}
           and all('automatic_https' not in srv for srv in servers.values()), 'unexpected original TLS')
    for srv in servers.values():
        srv['automatic_https'] = {'disable_certificates': True}
    files = [dict(certificate=f'/certs/{n}.crt', key=f'/certs/{n}.key') for n in range(7)]
    expected['apps']['tls'] = dict(certificates=dict(load_files=files),
                                    automation=dict(policies=[dict(disable_ocsp_stapling=True)]))
    canonical = json.dumps(active, sort_keys=True, separators=(',', ':'), ensure_ascii=False,
                           allow_nan=False).encode()
    _check(_sha(canonical) == RETAIL_PASSIVE and active == expected, 'unreviewed passive entry')
    mounts = [m for m in edge['Mounts'] if m['Destination'].startswith('/certs')]
    _check(len(mounts) == 14 and {m['Destination'] for m in mounts} == {p for f in files for p in f.values()}
           and all(m['Type'] == 'bind' and m['RW'] is False for m in mounts)
           and all(m['Type'] != 'volume' for m in edge['Mounts'])
           and edge['HostConfig']['ReadonlyRootfs'] is True, 'non-private certificate mounts')


def _retail_receipts(pin, prep):
    assets = fleet.read_record(Path(prep['assetsReceipt']), pin['assetsSha256'])
    indexes = fleet.read_record(Path(prep['indexesReceipt']), pin['indexesSha256'])
    _check(pin['manifest'] == assets['manifest'] == RETAIL_ASSETS
           and assets['files'] == 261 and assets['entries'] == 6
           and indexes['toolSha256'] == RETAIL_INDEX, 'retail set mismatch')


def _distinct(old, new):
    for key in ('container', 'containerId', 'address'):
        _check(len({p[key] for doc in (old, new) for p in doc['slots'].values()}) == 6, 'overlapping ' + key)
    _check(all(old[k] != new[k] for k in ('dnsConfig', 'dnsId', 'caddyId'))
           and all(old[k] == new[k] for k in ('network', 'site', 'refundFix')), 'wrong pair')


def _states(original, pair, target):
    weights, hosts = original
    _check(weights == ('new-api\n' + ''.join(ip + ' 50\n' for ip in pair)).encode()
           and target.encode() not in hosts.split() and len(set((*pair, target))) == 3, 'wrong starting pool')
    staged = ('new-api\n' + ''.join(ip + ' 95\n' for ip in pair) + target + ' 10\n').encode()
    selected = dns.replace_gateway_hosts(hosts.decode(), [*pair, target], pair[1])
    _check(dns.replace_gateway_hosts(selected, pair, pair[1]).encode() == hosts,
           'DNS change is not reversible')
    return original, (staged, hosts), (staged, selected.encode())


def _snapshot(root, identity):
    _check(_directory(root) == identity and _sha((root / 'Corefile').read_bytes()) == CORE,
           'resolver mount changed')
    values = []
    for name in ('weights', 'hosts'):
        path = root / name
        meta = path.lstat()
        _check(stat.S_ISREG(meta.st_mode) and meta.st_uid == os.geteuid() and meta.st_nlink == 1
               and stat.S_IMODE(meta.st_mode) == 0o644 and meta.st_size < 1 << 20, 'unsafe DNS file')
        values.append(path.read_bytes())
    return tuple(values)


def _move(root, identity, states, source, dest):
    _check((source, dest) in ((0, 1), (1, 2), (2, 1), (1, 0))
           and _snapshot(root, identity) == states[source], 'unexpected DNS state')
    which = min(source, dest)
    path = root / ('weights', 'hosts')[which]
    dns.atomic(path, states[dest][which].decode())
    fd = os.open(root, os.O_DIRECTORY)
    try:
        os.fsync(fd)
    finally:
        os.close(fd)
    _check(_snapshot(root, identity) == states[dest], 'DNS write not confirmed')


def _restore(root, identity, states, verify_old, resolve):
    # Re-read after every exception. A lost response to rename/fsync is not
    # permission to overwrite unknown state, nor evidence that no write happened.
    for i in (2, 1):
        current = _snapshot(root, identity)
        _check(current in states[:i+1], 'foreign DNS change; keep both fleets')
        if current == states[i]:
            verify_old()
            try:
                _move(root, identity, states, i, i-1)
            except OSError:
                if _snapshot(root, identity) != states[i-1]:
                    raise
            if i == 2:
                _check(resolve('withdraw') is True, 'old addresses not confirmed; keep both fleets')
    _check(_snapshot(root, identity) == states[0] and resolve('restored') is True,
           'rollback requires investigation; keep both fleets')


def _cycle(root, identity, states, check_forward, verify_old, resolve, observe):
    _check(_snapshot(root, identity) == states[0] and resolve('before') is True, 'baseline drift')
    check_forward()
    try:
        _move(root, identity, states, 0, 1)
        _check(resolve('prepared') is True, 'weight reload not verified')
        check_forward()
        _move(root, identity, states, 1, 2)
        _check(resolve('selected') is True and observe() is True, 'public canary not verified')
    finally:
        _restore(root, identity, states, verify_old, resolve)


def _plan(path, digest, handles):
    _locks(handles)
    _directory(path.parent)
    grant = fleet.read_record(path, digest)
    _check(path.name == 'domestic-dns-canary.json' and grant['scope'] == 'cn-http-5-percent-return'
           and grant['baseline'] == list(BASELINE) and grant['site'] == 'gateway-production'
           and type(grant['issuedAt']) is int and grant['writerGeneration'] == 5 and grant['backgroundTransfer'] is False
           and grant['d1'] is False and grant['recovery'] is False,
           'wrong release scope')
    old = _enrolled(MARKER, BASELINE[0], 0)
    root = Path(old['dnsConfig'])
    pair = [old['slots'][k]['address'] for k in ('blue', 'green')]
    original = tuple(v.encode() for v in (grant['weights'], grant['hosts']))
    _check([_sha(v) for v in original] == list(BASELINE[1:]), 'wrong rollback bytes')
    return grant, old, root, _directory(root), _states(original, pair, grant['candidateAddress'])


def recover(path, digest, *, handles, resolve):
    """Resume a recorded return, even after a supervisor crash or candidate loss."""
    _, old, root, identity, states = _plan(path, digest, handles)

    def verify_old():
        _locks(handles)
        _check(_enrolled(MARKER, BASELINE[0], 0) == old, 'original fleet changed')

    _restore(root, identity, states, verify_old, resolve)


def exercise(path, digest, *, handles, guard, resolve, observe):
    """One supervised round trip. Hooks must bound waits and continuously monitor.

    guard: verify the independent release, health and rollback evidence. resolve:
    verify resolver convergence at each named step. observe: prove actual public
    selection. No callback is allowed to terminate a node. Return is NOT drain.
    """
    grant, old, root, identity, states = _plan(path, digest, handles)
    candidate = path.with_name(MARKER.name)
    _check(candidate.parent != MARKER.parent, 'candidate must not replace live registration')

    def verify_old():
        _locks(handles)
        _check(_enrolled(MARKER, BASELINE[0], 0) == old, 'original fleet changed')

    def check_forward():
        verify_old()
        # Legacy grants are strictly for the original outbox candidate. Never
        # infer which peer was intended from the state of a running container.
        group = 1
        if 'candidateRevision' in grant:
            _check(grant['candidateRevision'] == fleet.RETAIL, 'unapproved candidate revision')
            group = 2
        new = _enrolled(candidate, grant['candidateMarker'], group)
        _distinct(old, new)
        _check(new['slots']['blue']['address'] == grant['candidateAddress']
               and fleet.read_record(path, digest) == grant and guard(old, new) is True
               and 0 <= time.time() - grant['issuedAt'] <= 120, 'stale or incomplete approval')
        _locks(handles)

    # A second invocation with the same grant is not a recovery action. Consume
    # it durably before the first change; recovery never needs a new grant.
    with path.with_suffix('.consumed').open('xb') as receipt:
        receipt.write(digest.encode())
        receipt.flush()
        os.fsync(receipt.fileno())
    directory = os.open(path.parent, os.O_DIRECTORY)
    try:
        os.fsync(directory)
    finally:
        os.close(directory)
    _cycle(root, identity, states, check_forward, verify_old, resolve, observe)
