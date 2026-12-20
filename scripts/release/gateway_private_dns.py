"""Inspect or change an already provisioned private DNS Gateway traffic pool.

This command never installs DNS, replaces application containers, or reloads
Caddy. The release marker binds container identities, the unchanged ingress
configuration, and candidate preparation receipts to the selected environment.
"""
import argparse
import copy
import fcntl
import hashlib
import ipaddress
import json
import os
from pathlib import Path
import subprocess
import tempfile


def docker(*args):
    return subprocess.check_output(['docker', *args], stderr=subprocess.DEVNULL, timeout=15)


def inspect(name):
    return json.loads(docker('inspect', name))[0]


def atomic(path, text):
    with tempfile.NamedTemporaryFile(dir=path.parent, delete=False) as stream:
        temporary = Path(stream.name)
        try:
            os.fchmod(stream.fileno(), 0o644)
            stream.write(text.encode())
            stream.flush()
            os.fsync(stream.fileno())
            os.replace(temporary, path)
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


def preparation(marker, color):
    # Some earlier releases wrote the new pool beside the original receipts.
    # Prefer the current slot record, never silently reuse the old pool.
    candidate = marker.get('prepared' + color.title())
    if candidate is None:
        candidate = marker['prepared'][color]
    if candidate.get('container', marker[color]) != marker[color]:
        raise ValueError('Preparation belongs to another slot')
    return candidate


def refund_record(path, marker):
    # Unenrolled installations historically ship this controller as a single file.
    if 'refundFleetSha256' not in marker:
        try:
            (path.parent / 'domestic-refund-fleet.json').lstat()
        except FileNotFoundError:
            return None
    from gateway_refund_fleet import load
    return load(path, marker)


def replace_gateway_hosts(current, addresses, alternate):
    preserved = []
    for line in current.splitlines():
        fields = line.split('#', 1)[0].split()
        if len(fields) < 2 or not any(name in ('new-api', 'new-api-green') for name in fields[1:]):
            preserved.append(line)
            continue
        other = [name for name in fields[1:] if name not in ('new-api', 'new-api-green')]
        if other:
            preserved.append(fields[0] + ' ' + ' '.join(other))
    return ''.join(ip + ' new-api\n' for ip in addresses) + alternate + ' new-api-green\n' + ''.join(line + '\n' for line in preserved)


def internal_listener(config, addresses, resolver=None):
    """Add a container-network-only listener without changing existing routes."""
    wanted = copy.deepcopy(config)
    proxies = []
    def visit(value):
        if isinstance(value, dict):
            if value.get('handler') == 'reverse_proxy' and [x.get('dial') for x in value.get('upstreams', [])] == ['new-api:3000', 'new-api-green:3000']:
                proxies.append(value)
            for child in value.values():
                visit(child)
        elif isinstance(value, list):
            for child in value:
                visit(child)
    visit(config['apps']['http']['servers'])
    if not proxies or any(proxy != proxies[0] for proxy in proxies):
        raise ValueError('Ambiguous current Gateway proxy')
    listeners = []
    for address in addresses:
        ip = ipaddress.ip_address(address)
        if not ip.is_private or ip.is_loopback or ip.is_unspecified:
            raise ValueError('Internal listener must bind an explicit private container address')
        listeners.append(('[' + str(ip) + ']' if ip.version == 6 else str(ip)) + ':3000')
    if not listeners:
        raise ValueError('An internal listener address is required')
    proxy = copy.deepcopy(proxies[0])
    if resolver is not None:
        address = ipaddress.ip_address(resolver)
        if not address.is_private or address.is_loopback or address.is_unspecified:
            raise ValueError('Internal resolver must use an explicit private container address')
        endpoint = ('[' + str(address) + ']' if address.version == 6 else str(address)) + ':53'
        proxy.setdefault('transport', {'protocol': 'http'})['resolver'] = {'addresses': [endpoint]}
    # A paid POST that has reached upstream must never be replayed on failover.
    proxy['load_balancing'].pop('try_duration', None)
    proxy['load_balancing'].pop('try_interval', None)
    wanted['apps']['http']['servers']['gateway_internal'] = {
        'listen': listeners, 'routes': [{'handle': [proxy]}],
    }
    return wanted


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--marker', type=Path, required=True)
    operations = parser.add_subparsers(dest='operation', required=True)
    operations.add_parser('status')
    operations.add_parser('rollback')
    operations.add_parser('check-refund')
    split = operations.add_parser('split')
    split.add_argument('--green-percent', type=int, choices=range(101), required=True)
    args = parser.parse_args()
    deploy = args.marker.parent.parent
    with (deploy / '.gateway-blue-green.lock').open('rb' if args.operation == 'check-refund' else 'a') as lock:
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
        if hashlib.sha256(active.strip()).hexdigest() != marker['caddyConfigSha256']:
            raise ValueError('Ingress configuration changed; reconcile routing before continuing')
        root = Path(marker['dnsConfig'])
        if args.operation == 'status':
            print(json.dumps({'mode': marker['mode'], 'blue': marker['blue'],
                              'green': marker['green'], 'hosts': (root / 'hosts').read_text(),
                              'weights': (root / 'weights').read_text(), 'caddyUnchanged': True}, indent=2))
            return
        dns = inspect(marker['dns'])
        if not dns['State']['Running']:
            raise ValueError('Private resolver is not running')
        record = refund_record(args.marker, marker)

        def address(role):
            node = inspect(marker[role])
            if record is not None:
                ip = fleet.target(record, role, node, preparation(marker, role))
                if role == 'fallback':
                    fleet.reserve(record, caddy, node, docker, active)
                return ip
            if role != 'fallback':
                return prepared(marker, node, preparation(marker, role))
            if node['State'].get('Health', {}).get('Status') != 'healthy':
                raise ValueError('Recorded fallback is not healthy')
            return str(ipaddress.ip_address(node['NetworkSettings']['Networks'][marker['network']]['IPAddress']))

        def confirm():
            if args.marker.read_bytes() != original or refund_record(args.marker, marker) != record:
                raise ValueError('Routing evidence changed; keep current traffic')

        if record is not None:
            import gateway_refund_fleet as fleet
            fleet.resolver(record, dns, root)
        if args.operation == 'check-refund':
            if record is None:
                raise ValueError('No approved refund fleet')
            for role in fleet.SLOTS:
                address(role)
            confirm()
            print(json.dumps({'scope': 'domestic-refund-routing-only', 'verifiedSlots': 3,
                              'refundFleetSha256': marker['refundFleetSha256'], 'trafficChanged': False}))
            return
        if args.operation == 'rollback':
            # Don't make recovery depend on either failed primary being reachable.
            ip = address('fallback')
            confirm()
            atomic(root / 'weights', 'new-api\n' + ip + ' 100\n')
            atomic(root / 'hosts', replace_gateway_hosts((root / 'hosts').read_text(), [ip], ip))
        else:
            addresses = {}
            for color, share in (('blue', 100 - args.green_percent), ('green', args.green_percent)):
                if share:
                    addresses[color] = (address(color), share)
            if record is not None:
                address('fallback')
            confirm()
            # Update weights first, then atomically expose only prepared positive-weight targets.
            atomic(root / 'weights', 'new-api\n' + ''.join(f'{ip} {share}\n' for ip, share in addresses.values()))
            alternate = addresses.get('green', addresses.get('blue'))[0]
            atomic(root / 'hosts', replace_gateway_hosts((root / 'hosts').read_text(), [ip for ip, _ in addresses.values()], alternate))
        print('Private DNS updated; public listeners and existing connections unchanged. Observe rollout gates before proceeding.')


if __name__ == '__main__':
    main()
