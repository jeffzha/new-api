"""Inspect or change an already provisioned private DNS Gateway traffic pool.

This command never installs DNS, replaces application containers, or reloads
Caddy. The release marker binds container identities, the unchanged ingress
configuration, and candidate preparation receipts to the selected environment.
"""
import argparse
import fcntl
import hashlib
import ipaddress
import json
import os
from pathlib import Path
import stat
import subprocess
import tempfile


def docker(*args):
    return subprocess.check_output(['docker', *args], stderr=subprocess.DEVNULL, timeout=15)


def inspect(name):
    return json.loads(docker('inspect', name))[0]


def atomic(path, text, metadata=None):
    with tempfile.NamedTemporaryFile(dir=path.parent, delete=False) as stream:
        temporary = Path(stream.name)
        try:
            if metadata is not None:
                os.fchown(stream.fileno(), metadata.st_uid, metadata.st_gid)
            os.fchmod(stream.fileno(), stat.S_IMODE(metadata.st_mode) if metadata else 0o644)
            stream.write(text.encode())
            stream.flush()
            os.fsync(stream.fileno())
            os.replace(temporary, path)
            if metadata is not None:
                directory = os.open(path.parent, os.O_RDONLY | os.O_DIRECTORY)
                try:
                    os.fsync(directory)
                finally:
                    os.close(directory)
        finally:
            temporary.unlink(missing_ok=True)


def prepared(marker, node, candidate):
    if node['State'].get('Health', {}).get('Status') != 'healthy':
        raise ValueError('Target container has not passed its health check')
    if node['Id'] != candidate['containerId'] or node['Image'] != candidate['imageId']:
        raise ValueError('Prepared target identity changed; run release gates again')
    for kind in ('assets', 'indexes'):
        receipt = json.loads(Path(candidate[kind + 'Receipt']).read_text())
        if receipt.get('ready') is not True:
            raise ValueError(kind + ' preparation is not ready')
    address = node['NetworkSettings']['Networks'][marker['network']]['IPAddress']
    return str(ipaddress.ip_address(address))


def verify_cold_start(marker, caddy, active):
    """Check the configuration Caddy's actual start command will read."""
    if startup := marker.get('fixedResolverStartupReceipt'):
        from gateway_explicit_resolver_plan import verify_startup_resolver

        receipt = json.loads(Path(startup).read_bytes())
        if receipt.get('startupWritten') is not True:
            raise ValueError('Persistent resolver startup proof was not applied')
        verify_startup_resolver(marker, caddy, active, receipt)
        return
    recovery = marker.get('caddyStartupRecoveryReceipt')
    if recovery is not None:
        from gateway_caddy_recovery import CADDY, verify_persisted

        if marker['caddy'] != CADDY or not __debug__:
            raise ValueError('Unsupported Caddy recovery receipt')
        receipt = json.loads(Path(recovery).read_text())
        if (receipt.get('startupWritten') is not True or
                receipt.get('activeSha256') != marker['caddyConfigSha256']):
            raise ValueError('Caddy startup recovery proof has not been applied to the recorded ingress')
        verify_persisted(caddy, active, receipt)
        return
    if caddy['Path'] != 'caddy':
        raise ValueError('Unrecognized Caddy entry point; inspect cold-start recovery')
    command = caddy['Args']
    if command == ['run', '--config', '/etc/caddy/Caddyfile']:
        target = '/etc/caddy/Caddyfile'
        mounts = [m for m in caddy['Mounts'] if m['Destination'] == target and m['Type'] == 'bind']
        if len(mounts) != 1:
            raise ValueError('Unrecognized Caddyfile mount; inspect cold-start recovery')
        source = Path(mounts[0]['Source'])
        # A file replacement can leave the running container pinned to the old
        # inode, but a restart remounts the current host path.
        body = source.read_bytes()
        if body != docker('exec', marker['caddy'], 'cat', target):
            raise ValueError('Caddyfile host path and running mount differ; inspect cold-start recovery')
        startup = docker('exec', marker['caddy'], 'caddy', 'adapt', '--adapter', 'caddyfile',
                         '--config', target)
        if source.read_bytes() != body:
            raise ValueError('Caddyfile changed while checking cold-start recovery')
    elif command in (['run', '--resume'], ['run', '--config', '/etc/caddy/Caddyfile', '--resume']):
        # Confirm where --resume reads, rather than assuming a host path.
        env = dict(v.split('=', 1) for v in caddy['Config']['Env'] if '=' in v)
        if env.get('XDG_CONFIG_HOME') != '/config':
            raise ValueError('Unrecognized Caddy autosave location')
        if json.loads(active).get('admin', {}).get('config', {}).get('persist') is False:
            raise ValueError('Caddy is not persisting configuration to its autosave')
        startup = docker('exec', marker['caddy'], 'cat', '/config/caddy/autosave.json')
    else:
        raise ValueError('Unrecognized Caddy start command; inspect cold-start recovery')
    if json.loads(startup) != json.loads(active):
        raise ValueError('Caddy cold-start configuration differs from live ingress')


def verify_fixed_pool(marker):
    addresses = []
    for color in ('blue', 'green'):
        node = inspect(marker[color])
        address = prepared(marker, node, marker['prepared'][color])
        endpoint = node['NetworkSettings']['Networks'][marker['network']]
        if (not node['State'].get('Running') or
                node['HostConfig']['RestartPolicy']['Name'] not in ('always', 'unless-stopped') or
                (endpoint.get('IPAMConfig') or {}).get('IPv4Address') != address):
            raise ValueError(f'{color} requires Docker auto-restart and a fixed edge IPv4 address')
        addresses.append(address)
    if len(set(addresses)) != len(addresses):
        raise ValueError('Blue and green must have separate edge addresses')
    return addresses


def record_recovery(path, marker, original, caddy, active, receipt_path, expected_marker, apply):
    from gateway_caddy_recovery import CADDY, check_headroom, durable_write, verify_persisted

    if marker['caddy'] != CADDY or not __debug__:
        raise ValueError('Unsupported Caddy recovery receipt')
    if hashlib.sha256(original).hexdigest() != expected_marker:
        raise ValueError('Marker changed; inspect the current marker and retry')
    meta = path.lstat()
    meta_receipt = receipt_path.lstat()
    if (path.resolve() != path or not stat.S_ISREG(meta.st_mode) or meta.st_nlink != 1 or meta.st_mode & 0o077 or
            receipt_path.resolve() != receipt_path or not stat.S_ISREG(meta_receipt.st_mode) or
            meta_receipt.st_uid != meta.st_uid or meta_receipt.st_mode & 0o077 or
            not receipt_path.is_relative_to(path.parent.parent.parent / 'releases')):
        raise ValueError('Recovery and marker must be private regular files in the trusted deployment directories')
    receipt = json.loads(receipt_path.read_text())
    digest = hashlib.sha256(active.strip()).hexdigest()
    if receipt.get('startupWritten') is not True or receipt.get('activeSha256') != digest:
        raise ValueError('Recovery receipt is not for the current running Caddy config')
    if not inspect(marker['dns'])['State'].get('Running'):
        raise ValueError('Private resolver is not running')
    root = Path(marker['dnsConfig'])
    represented = [prepared(marker, inspect(marker[color]), marker['prepared'][color]) for color in ('blue', 'green')]
    weights_file = root / 'weights'
    weight_source = weights_file.read_bytes()
    weights = weight_source.decode().strip().splitlines()
    hosts_file = root / 'hosts'
    host_source = hosts_file.read_bytes()
    pool = [line.split('#', 1)[0].split() for line in host_source.decode().splitlines()]
    addresses = [row[0] for row in pool if 'new-api' in row[1:]]
    if set(weights[1:]) != {ip + ' 50' for ip in represented} or weights[:1] != ['new-api'] or len(weights) != 3:
        raise ValueError('Recovery preparation requires the recorded old pool at 50/50')
    if sorted(addresses) != sorted(represented):
        raise ValueError('Resolver hosts do not represent the recorded 50/50 pool')
    if inspect(marker['fallback'])['State'].get('Health', {}).get('Status') != 'healthy':
        raise ValueError('Recorded fallback is unhealthy')
    verify_persisted(caddy, active, receipt)
    output = {'ready': True, 'markerWritten': False, 'changedTraffic': False, 'currentPool': represented,
              'oldMarkerSha256': expected_marker, 'activeSha256': digest}
    if apply:
        output['peakCPU'] = check_headroom((str(path.parent), str(root)))
        verify_persisted(caddy, active, receipt)
        current = path.lstat()
        if ((meta.st_dev, meta.st_ino) != (current.st_dev, current.st_ino) or path.read_bytes() != original or
                hosts_file.read_bytes() != host_source or weights_file.read_bytes() != weight_source):
            raise ValueError('Marker or DNS files changed before recording recovery')
        backup = receipt_path.parent / ('gateway-routing-mode.' + expected_marker + '.before.json')
        if backup.exists():
            if backup.is_symlink() or backup.read_bytes() != original or backup.stat().st_mode & 0o077:
                raise ValueError('Existing marker backup is not the verified original')
        else:
            durable_write(backup, original)
        marker['caddyConfigSha256'] = digest
        marker['caddyStartupRecoveryReceipt'] = str(receipt_path)
        atomic(path, json.dumps(marker, indent=2) + '\n', metadata=meta)
        output['markerWritten'] = True
    return output


def write_gateway_pool(root, addresses, alternate):
    hosts = root / 'hosts'
    weights = root / 'weights'
    retained = []
    managed = {'new-api', 'new-api-green'}
    for line in hosts.read_text().splitlines():
        content, separator, comment = line.partition('#')
        fields = content.split()
        if not set(fields[1:]) & managed:
            retained.append(line)
            continue
        aliases = [name for name in fields[1:] if name not in managed]
        if aliases:
            retained.append(' '.join([fields[0], *aliases]) + (' #' + comment if separator else ''))
        elif separator:
            retained.append('#' + comment)
    previous_weights = weights.read_text()
    rows = [line.split('#', 1)[0].split() for line in previous_weights.splitlines()]
    rows = [row for row in rows if row]
    if not rows or rows[0] != ['new-api'] or any(len(row) != 2 for row in rows[1:]):
        raise ValueError('Unexpected DNS weights; reconcile other resolver records before changing the pool')
    next_hosts = ''.join(ip + ' new-api\n' for ip, _ in addresses) + alternate + ' new-api-green\n'
    if retained:
        next_hosts += '\n'.join(retained) + '\n'
    next_weights = 'new-api\n' + ''.join(f'{ip} {share}\n' for ip, share in addresses)
    atomic(weights, next_weights)
    try:
        atomic(hosts, next_hosts)
    except OSError:
        atomic(weights, previous_weights)
        raise


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--marker', type=Path, required=True)
    operations = parser.add_subparsers(dest='operation', required=True)
    operations.add_parser('status')
    operations.add_parser('verify-recovery', help='Verify candidate pool prerequisites before permanent promotion')
    operations.add_parser('rollback')
    record = operations.add_parser('record-recovery', help='Bind the current 50/50 pool to applied Caddy recovery proof')
    record.add_argument('--receipt', type=Path, required=True)
    record.add_argument('--expect-marker-sha256', required=True)
    record.add_argument('--apply', action='store_true')
    split = operations.add_parser('split')
    split.add_argument('--green-percent', type=int, choices=range(101), required=True)
    split.add_argument('--require-recovery', action='store_true',
                       help='Check cold-start recovery under the same lock as the permanent traffic change')
    args = parser.parse_args()
    deploy = args.marker.parent.parent
    with (deploy / '.gateway-blue-green.lock').open('a') as lock:
        fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        original = args.marker.read_bytes()
        marker = json.loads(original)
        if marker['mode'] != 'private-dns':
            raise ValueError('Environment does not use private DNS routing')
        caddy = inspect(marker['caddy'])
        if caddy['Id'] != marker['caddyId']:
            raise ValueError('Caddy identity changed; confirm its new active configuration first')
        active = docker('exec', marker['caddy'], 'curl', '-fsS', '--max-time', '5',
                        'http://127.0.0.1:2019/config/')
        if args.operation == 'record-recovery':
            with (deploy / '.ops-blue-green.lock').open('rb') as ops_lock:
                fcntl.flock(ops_lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
                result = record_recovery(args.marker, marker, original, caddy, active, args.receipt,
                                         args.expect_marker_sha256, args.apply)
            print(json.dumps(result))
            return
        recovered_after_restart = hashlib.sha256(active.strip()).hexdigest() != marker['caddyConfigSha256']
        if recovered_after_restart:
            if not (marker.get('caddyStartupRecoveryReceipt') or marker.get('fixedResolverStartupReceipt')):
                raise ValueError('Ingress configuration changed; reconcile routing before continuing')
            verify_cold_start(marker, caddy, active)
        root = Path(marker['dnsConfig'])
        if args.operation == 'status':
            print(json.dumps({'mode': marker['mode'], 'blue': marker['blue'],
                              'green': marker['green'], 'hosts': (root / 'hosts').read_text(),
                              'weights': (root / 'weights').read_text(), 'caddyUnchanged': True}, indent=2))
            return
        if not inspect(marker['dns'])['State']['Running']:
            raise ValueError('Private resolver is not running')
        if args.operation == 'verify-recovery' or (args.operation == 'split' and args.require_recovery):
            if not recovered_after_restart:
                verify_cold_start(marker, caddy, active)
            ips = verify_fixed_pool(marker)
            if args.operation == 'verify-recovery':
                print(json.dumps({'ready': True, 'caddyColdStartMatches': True,
                                  'fixedPool': ips, 'changedTraffic': False}))
                return
        if args.operation == 'rollback':
            fallback = inspect(marker['fallback'])
            if fallback['State'].get('Health', {}).get('Status') != 'healthy':
                raise ValueError('Recorded fallback is not healthy')
            ip = str(ipaddress.ip_address(fallback['NetworkSettings']['Networks'][marker['network']]['IPAddress']))
            write_gateway_pool(root, [(ip, 100)], ip)
        else:
            addresses = {}
            for color, share in (('blue', 100 - args.green_percent), ('green', args.green_percent)):
                if share:
                    addresses[color] = (prepared(marker, inspect(marker[color]), marker['prepared'][color]), share)
            # Update weights first, then atomically expose only prepared positive-weight targets.
            alternate = addresses.get('green', addresses.get('blue'))[0]
            write_gateway_pool(root, list(addresses.values()), alternate)
        print('Private DNS updated; public listeners and existing connections unchanged. Observe rollout gates before proceeding.')


if __name__ == '__main__':
    main()
