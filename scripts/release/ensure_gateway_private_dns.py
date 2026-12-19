"""Reconcile a recorded legacy Caddy resolver; native entry DNS is read-only."""
import ipaddress
import json
from pathlib import Path
import re
import subprocess
import sys
import tempfile
import time


class Deferred(ValueError):
    """Only fixed, non-sensitive phase names may be reported by the service."""


def require(ok, phase):
    if not ok:
        raise Deferred(phase)


def run(phase, *args):
    try:
        return subprocess.check_output(args, stderr=subprocess.DEVNULL, timeout=10)
    except (OSError, subprocess.SubprocessError) as exc:
        raise Deferred(phase) from exc


def binding(cfg):
    require(cfg['mode'] == 'private-dns' and cfg['snapshotSite'] == 'gateway-production'
            and cfg['network'] == 'new-api-seedance_edge', 'scope')
    edge, dns = [json.loads(run('inspect-'+key, 'docker', 'inspect', cfg[key]))[0]
                 for key in ('caddy', 'dns')]
    for node, key in ((edge, 'caddy'), (dns, 'dns')):
        require(node['Name'] == '/'+cfg[key] and re.fullmatch('[0-9a-f]{64}', node['Id'])
                and node['State']['Running'] and node['State']['Pid'] > 1, 'identity-'+key)
    require(edge['Id'] == cfg['caddyId'] and edge['Id'] != dns['Id'], 'entry-id')
    network = cfg['network']
    endpoint = edge['NetworkSettings']['Networks'][network]
    resolver = dns['NetworkSettings']['Networks'][network]
    ip = ipaddress.IPv4Address(resolver['IPAddress'])
    require(endpoint['NetworkID'] and endpoint['NetworkID'] == resolver['NetworkID']
            and ip.is_private and not ip.is_loopback and not ip.is_unspecified
            and str(ip) == (resolver.get('IPAMConfig') or {}).get('IPv4Address'), 'fixed-resolver')
    return edge, dns, str(ip)


def check_native(edge, ip, body):
    host = edge['HostConfig']
    require(set(edge['NetworkSettings']['Networks']) == {
        'new-api-seedance_edge', 'model-mock-net', 'cn-gateway-backup-compat'}, 'native-networks')
    require(host['Dns'] == [ip] and host['DnsOptions'] == ['timeout:1', 'attempts:1']
            and not any(host.get(k) for k in ('DnsSearch', 'Links', 'ExtraHosts')), 'native-dns')
    paths = [m for m in edge['Mounts'] if m['Destination'] in ('/', '/etc', '/etc/caddy', '/etc/resolv.conf')
             or m['Destination'].startswith('/etc/caddy/')]
    require(len(paths) == 1 and paths[0]['Destination'] == '/etc/caddy'
            and paths[0]['Type'] == 'bind' and paths[0]['RW'] is False, 'native-mount')
    # Docker may generate ndots:0 itself. An explicit override in DnsOptions
    # disables forwarding single-label aliases and was rejected above.
    rows = [line.partition('#')[0].split() for line in body.decode().splitlines()]
    options = [v for r in rows if r and r[0] == 'options' for v in r[1:]]
    require([r for r in rows if r and r[0] == 'nameserver'] == [['nameserver', '127.0.0.11']]
            and all(not r or r[0] in ('nameserver', 'options') or r == ['search', '.'] for r in rows)
            and set(options) <= {'timeout:1', 'attempts:1', 'ndots:0', 'edns0', 'trust-ad'}
            and {'timeout:1', 'attempts:1'} <= set(options),
            'native-resolv-conf')


def once(marker, *, check=False):
    original = marker.read_bytes()
    cfg = json.loads(original)
    edge, dns, ip = binding(cfg)
    cid = edge['Id']
    pid = edge['State']['Pid']

    def read():
        return run('read-resolver', 'docker', 'exec', cid, 'cat', '/etc/resolv.conf')

    def revalidate():
        current, server, address = binding(cfg)
        require(marker.read_bytes() == original and current['State']['Pid'] == pid
                and current['Args'] == edge['Args'] and server['Id'] == dns['Id']
                and address == ip and all(a['NetworkSettings']['Networks'] == b['NetworkSettings']['Networks']
                                          for a, b in ((current, edge), (server, dns))), 'binding-changed')

    if edge['Args'] == ['run', '--config', '/etc/caddy/entry.json']:
        check_native(edge, ip, read())
        if check:
            revalidate()
        return 'native-verified'
    require(edge['Args'] == ['run', '--config', '/etc/caddy/Caddyfile']
            and not edge['HostConfig'].get('Dns') and any(
                m['Destination'] == '/etc/caddy/Caddyfile' and m['Type'] == 'bind' and not m['RW']
                for m in edge['Mounts']) and not any(m['Destination'] in ('/', '/etc', '/etc/caddy',
                '/etc/caddy/entry.json', '/etc/resolv.conf') for m in edge['Mounts']), 'unsupported-entry')
    body = (f'nameserver {ip}\nnameserver 127.0.0.11\nsearch .\n'
            'options edns0 trust-ad ndots:0 timeout:1 attempts:1\n').encode()
    if read() == body:
        if check:
            revalidate()
        return 'legacy-verified'
    require(not check, 'legacy-drift')
    revalidate()
    source = marker.parent/'resolv.private'
    # Never truncate a previous resolver inode. The private file may still
    # be referenced by a running namespace during a rollback.
    tmp = tempfile.NamedTemporaryFile(dir=marker.parent, delete=False)
    staged = Path(tmp.name)
    try:
        with tmp:
            tmp.write(body)
        staged.replace(source)
    finally:
        staged.unlink(missing_ok=True)
    run('copy-resolver', 'docker', 'cp', str(source), cid+':/tmp/gateway-resolv.private')
    revalidate()
    run('bind-resolver', 'nsenter', '-t', str(pid), '-m', '--root', '--wd=/', '--',
        '/bin/mount', '--bind', '/tmp/gateway-resolv.private', '/etc/resolv.conf')
    require(read() == body, 'verify-restored')
    print('Restored Gateway private resolver without reloading Caddy', flush=True)
    return 'legacy-restored'


def main():
    if len(sys.argv) not in (2, 3) or (len(sys.argv) == 3 and sys.argv[2] not in ('--once', '--check')):
        sys.exit('usage: ensure_gateway_private_dns.py MARKER [--once|--check]')
    single = len(sys.argv) == 3
    while True:
        try:
            status = once(Path(sys.argv[1]), check=sys.argv[-1] == '--check')
            if single:
                print(status)
                return
        except (OSError, LookupError, TypeError, ValueError, AttributeError) as exc:
            phase = str(exc) if isinstance(exc, Deferred) else type(exc).__name__
            print('Resolver reconciliation deferred: '+phase, flush=True)
            if single:
                sys.exit(1)
        time.sleep(5)


if __name__ == '__main__':
    main()
