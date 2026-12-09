"""Stage a parallel fixed DNS resolver without updating public Caddy or its clients."""
import argparse
from contextlib import ExitStack
import fcntl
import json
from pathlib import Path
import re
import subprocess
import time

from gateway_caddy_recovery import check_headroom, health, sha
from gateway_pin_zero_candidate import DEPLOY, EDGE, MARKER, SPACE_LOCK, require
from gateway_private_dns import docker, inspect
from gateway_stage_fixed_candidate import disk_live


ORIGINAL = 'cn-gateway-dns-20261125'
NAME = 'cn-gateway-dns-fixed-20261210'
IP = '172.19.0.45'
IMAGE = 'sha256:8356d485a50f82e68697b639ee5c12fb6833d958a39ef72f5c5c103e5bdc7ac5'
DNS_DIR = DEPLOY / 'gateway-private-dns'
CORE_SHA = '6b8ec2e25f38fb9a7b2c63a7007d5accaee07635f5f5a9ef7c4dca3e095e3ea8'
LOADER = '/lib/ld-musl-x86_64.so.1'
ARGS = ['--library-path', '/usr/lib:/lib', '/usr/bin/coredns', '-conf', '/config/Corefile']


def creation_args():
    return ['create', '--pull=never', '--name', NAME, '--network', EDGE, '--ip', IP,
            '--restart', 'unless-stopped', '--user', '65534:65534', '--read-only', '--cap-drop', 'ALL',
            '--security-opt', 'no-new-privileges:true', '--cpus', '0.25', '--memory', '128m',
            '--memory-swap', '256m', '--log-driver', 'json-file', '--log-opt', 'max-size=2m',
            '--log-opt', 'max-file=2', '--label', 'release.scope=domestic-gateway-private-dns',
            '--mount', f'type=bind,src={DNS_DIR},dst=/config,readonly', '--entrypoint', LOADER, IMAGE, *ARGS]


def resolver_ok(container, expected_ip, fixed=False):
    cfg, host = container['Config'], container['HostConfig']
    endpoint = container['NetworkSettings']['Networks'][EDGE]
    mounts = [(m['Type'], m['Source'], m['Destination'], m['RW']) for m in container['Mounts']]
    return (container['Image'] == IMAGE and container['Path'] == LOADER and container['Args'] == ARGS and
            cfg['User'] == '65534:65534' and host['ReadonlyRootfs'] and not host.get('PortBindings') and
            host.get('CapDrop') == ['ALL'] and not host.get('CapAdd') and
            host.get('SecurityOpt') == ['no-new-privileges:true'] and host['NanoCpus'] == 250_000_000 and
            host['Memory'] == 128 * 1024**2 and host['MemorySwap'] == 256 * 1024**2 and
            mounts == [('bind', str(DNS_DIR), '/config', False)] and container['State']['Running'] and
            endpoint['IPAddress'] == expected_ip and (not fixed or
                ((endpoint.get('IPAMConfig') or {}).get('IPv4Address') == IP and
                 host['RestartPolicy']['Name'] == 'unless-stopped' and
                 set(container['NetworkSettings']['Networks']) == {EDGE})))


def addresses(caddy, resolver, name):
    raw = docker('exec', caddy, 'nslookup', '-type=A', name, resolver).decode()
    found = set(re.findall(r'^Address:\s+(172\.19\.\d+\.\d+)\s*$', raw, re.M))
    require(found and resolver not in found, f'Unexpected DNS answers for {name}')
    return sorted(found)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--apply', action='store_true')
    parser.add_argument('--expect-marker-sha256')
    args = parser.parse_args()
    with ExitStack() as stack:
        for path in (DEPLOY / '.gateway-blue-green.lock', DEPLOY / '.ops-blue-green.lock', SPACE_LOCK):
            lock = stack.enter_context(path.open('rb'))
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        raw = MARKER.read_bytes()
        marker = json.loads(raw)
        require(marker['mode'] == 'private-dns' and marker['dns'] == ORIGINAL and marker['network'] == EDGE
                and Path(marker['dnsConfig']) == DNS_DIR, 'Unexpected domestic private DNS topology')
        caddy = inspect(marker['caddy'])
        require(caddy['Id'] == marker['caddyId'] and caddy['State']['Running'], 'Ingress changed')
        active = docker('exec', marker['caddy'], 'wget', '-qO-', 'http://127.0.0.1:2019/config/')
        require(sha(active.strip()) == marker['caddyConfigSha256'], 'Ingress config differs from recovery receipt')
        old = inspect(ORIGINAL)
        old_ip = old['NetworkSettings']['Networks'][EDGE]['IPAddress']
        require(resolver_ok(old, old_ip) and sha((DNS_DIR / 'Corefile').read_bytes()) == CORE_SHA,
                'Private DNS runtime or Corefile changed')
        before = {name: addresses(marker['caddy'], old_ip, name) for name in ('new-api', 'new-api-green')}
        require(before == {'new-api': ['172.19.0.32', '172.19.0.33'], 'new-api-green': ['172.19.0.33']},
                'Old serving pool is not the expected 50/50 pair')
        require(NAME not in docker('ps', '-a', '--format', '{{.Names}}').decode().splitlines(),
                'Fixed resolver already exists; inspect rather than replacing it')
        network = json.loads(docker('network', 'inspect', EDGE))[0]
        require(all(x['IPv4Address'].split('/')[0] != IP for x in network['Containers'].values()),
                'Requested edge address is occupied')
        disk_live()
        health()
        peak = check_headroom((str(DNS_DIR),))
        report = {'ready': True, 'changedTraffic': False, 'resolver': NAME, 'fixedAddress': IP,
                  'previousResolverRetained': True, 'markerSha256': sha(raw), 'pool': before, 'peakCPU': peak}
        if args.apply:
            require(args.expect_marker_sha256 == sha(raw) and MARKER.read_bytes() == raw,
                    'Re-run read-only preflight against the current deployment marker')
            ident = docker(*creation_args()).decode().strip()
            try:
                disk_live()
                peak = max(peak, check_headroom((str(DNS_DIR),)))
                docker('start', ident)
                for attempt in range(4):
                    try:
                        after = {name: addresses(marker['caddy'], IP, name) for name in before}
                        break
                    except (ValueError, subprocess.SubprocessError):
                        if attempt == 3:
                            raise
                        time.sleep(.25)
                require(after == before and resolver_ok(inspect(ident), IP, fixed=True),
                        'Fixed private resolver does not match the existing route')
                health()
                peak = max(peak, check_headroom((str(DNS_DIR),)))
                require(MARKER.read_bytes() == raw and docker('exec', marker['caddy'], 'wget', '-qO-',
                        'http://127.0.0.1:2019/config/') == active, 'Serving configuration changed during preparation')
            except Exception:
                # The exact container created by this invocation has no ingress or client references.
                docker('rm', '-f', ident)
                raise
            report.update(containerId=ident, peakCPU=peak)
        report['applied'] = args.apply
        print(json.dumps(report, sort_keys=True))


if __name__ == '__main__':
    main()
