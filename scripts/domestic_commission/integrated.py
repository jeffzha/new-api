"""One-shot helpers for the guarded domestic release. No daemon or Docker calls."""
import ipaddress
import os
from pathlib import Path
import re
import stat
import tempfile

from ops_route import TENANT

PORT = 18443
GATEWAY = 'gateway-production'
ROUTE = '/run/domestic-commission-routing/current'


def gateway_settings(network):
    subnet = ipaddress.IPv4Network(network)
    if subnet.prefixlen < 16 or not any(subnet.subnet_of(ipaddress.IPv4Network(net))
                                       for net in ('10.0.0.0/8', '172.16.0.0/12', '192.168.0.0/16')):
        raise ValueError('reviewed private container network required')
    return {'AGENCY_COMMISSION_SOURCE_NETWORK': str(subnet), 'AGENCY_COMMISSION_SOURCE_PORT': str(PORT),
            'AGENCY_COMMISSION_SOURCE_CERT_FILE': '/run/domestic-commission/source.pem',
            'AGENCY_COMMISSION_SOURCE_KEY_FILE': '/run/domestic-commission/source-key.pem',
            'AGENCY_COMMISSION_SOURCE_CLIENT_CA_FILE': '/run/domestic-commission/ca.pem'}


def ops_settings(tenant):
    if tenant != TENANT:
        raise ValueError('exact domestic product tenant required')
    # No feature switches here: enablement and writer admission are separate.
    return {'OPS_DOMESTIC_COMMISSION_TENANT': tenant,
            'OPS_DOMESTIC_COMMISSION_SOURCE_ROUTE_FILE': ROUTE,
            'OPS_DOMESTIC_COMMISSION_SOURCE_CA_FILE': '/run/domestic-commission/ca.pem',
            'OPS_DOMESTIC_COMMISSION_CERT_FILE': '/run/domestic-commission/ops.pem',
            'OPS_DOMESTIC_COMMISSION_KEY_FILE': '/run/domestic-commission/ops-key.pem'}


def source_record(node, approved_id, network_name, network, generation):
    """Bind an inspected accepted slot, not an alias, host port or HTTP pool."""
    if (not re.fullmatch('[a-f0-9]{64}', approved_id) or node['Id'] != approved_id or
            node['State']['Status'] != 'running' or type(generation) is not int or not 0 < generation < 2**63):
        raise ValueError('accepted running slot and positive generation required')
    values = node['Config']['Env']
    required = dict(gateway_settings(network), OPS_GATEWAY_ID=GATEWAY)
    for key, value in required.items():
        if [s for s in values if s.startswith(key + '=')] != [key + '=' + value]:
            raise ValueError('unexpected gateway listener configuration')
    if any(s.startswith('AGENCY_COMMISSION_SOURCE_LISTEN_ADDRESS=') for s in values):
        raise ValueError('conflicting listener address')
    if (node['HostConfig'].get('NetworkMode') == 'host' or node['HostConfig'].get('PublishAllPorts') or
            (node['NetworkSettings'].get('Ports') or {}).get(f'{PORT}/tcp') or
            (node['HostConfig'].get('PortBindings') or {}).get(f'{PORT}/tcp')):
        raise ValueError('commission source must not be published')
    subnet = ipaddress.IPv4Network(network)
    address = ipaddress.IPv4Address(node['NetworkSettings']['Networks'][network_name]['IPAddress'])
    if address not in subnet or address in (subnet.network_address, subnet.broadcast_address):
        raise ValueError('source is outside reviewed slot network')
    return f'v1 {TENANT} {GATEWAY} {generation} {address}:{PORT}\n'.encode('ascii')


def switch_source(directory, expected, node, approved_id, network_name, network, probe, *, apply=False):
    """Call under the release lock with a fresh source-check callback.

    expected is the exact reviewed previous record (None only on first install).
    The group is inherited from the root-owned routing directory. Rollback is
    another reviewed forward change, never a restore of a stale generation.
    """
    import fcntl
    root = Path(directory)
    info = root.lstat()
    if (not root.is_absolute() or root.resolve() != root or not stat.S_ISDIR(info.st_mode) or
            info.st_uid != 0 or stat.S_IMODE(info.st_mode) != 0o750):
        raise ValueError('protected root-owned routing directory required')
    with os.fdopen(os.open(root / '.switch.lock', os.O_CREAT | os.O_RDWR | os.O_NOFOLLOW, 0o600), 'r+b') as lock:
        fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        path = root / 'current'
        previous = None
        if path.is_symlink() or path.exists():
            state = path.lstat()
            if (not stat.S_ISREG(state.st_mode) or state.st_uid or state.st_gid != info.st_gid or
                    stat.S_IMODE(state.st_mode) != 0o640 or state.st_size > 384):
                raise ValueError('unsafe previous source record')
            previous = path.read_bytes()
        if expected != previous:
            raise ValueError('source route changed; review again')
        generation = 0
        if previous is not None:
            match = re.fullmatch(rf'v1 {TENANT} {GATEWAY} ([1-9][0-9]*) ([0-9.]+):{PORT}\n', previous.decode('ascii'))
            if not match or ipaddress.IPv4Address(match[2]) not in ipaddress.IPv4Network(network):
                raise ValueError('unexpected previous source route')
            generation = int(match[1])
        record = source_record(node, approved_id, network_name, network, generation + 1)
        endpoint = 'https://' + record.decode('ascii').split()[-1]
        if probe(approved_id, endpoint) != {'source_ready': True, 'tenant': TENANT, 'gateway': GATEWAY}:
            raise ValueError('source-check failed')
        if apply:
            tmp = None
            try:
                with tempfile.NamedTemporaryFile(dir=root, prefix='.next-', delete=False) as output:
                    tmp = Path(output.name)
                    os.fchown(output.fileno(), 0, info.st_gid)
                    os.fchmod(output.fileno(), 0o640)
                    output.write(record)
                    output.flush()
                    os.fsync(output.fileno())
                os.replace(tmp, path)
                fd = os.open(root, os.O_RDONLY | os.O_DIRECTORY)
                try:
                    os.fsync(fd)
                finally:
                    os.close(fd)
            finally:
                if tmp is not None:
                    tmp.unlink(missing_ok=True)
        return record
