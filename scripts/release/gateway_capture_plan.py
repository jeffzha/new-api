"""Validate the exact production report-capture pool and render a gradual route plan."""
import argparse
from contextlib import ExitStack
import fcntl
import hashlib
import json
from pathlib import Path
import re
import subprocess
import time
import urllib.request

from gateway_caddy_recovery import check_headroom
from gateway_pin_zero_candidate import DEPLOY, EDGE, MARKER, RELEASE, SPACE_LOCK, TARGET
from gateway_private_dns import docker, inspect, prepared, verify_cold_start
from gateway_stage_fixed_candidate import ASSETS, BINARY, IMAGE, INDEXES, IP, NAME, REV, check_indexes

OLD = ('172.19.0.32', '172.19.0.33')
NEW = ('172.19.0.19', IP)
NAMES = (TARGET, NAME)
TIMER = 'cn-gateway-report-checkpoints.timer'
STAGES = (0, 5, 20, 50, 80, 100)


def check(condition, message):
    if not condition:
        raise ValueError(message)


def pool(share):
    old_share = 100 - share
    weights = (old_share // 2, old_share - old_share // 2, share - share // 2, share // 2)
    return [(ip, weight) for ip, weight in zip(OLD + NEW, weights, strict=True) if weight]


def gateway_proxies(config):
    def scan(node, selector=None):
        if isinstance(node, list):
            for entry in node:
                yield from scan(entry, selector)
        if isinstance(node, dict):
            if node.get('handler') == 'reverse_proxy' and node.get('upstreams') == [
                    {'dial': 'new-api:3000'}, {'dial': 'new-api-green:3000'}]:
                yield selector, node
            matches = node.get('match')
            if isinstance(matches, list):
                selector = next((host for match in matches if isinstance(match, dict)
                                 for host in match.get('host', [])), selector)
            for entry in node.values():
                yield from scan(entry, selector)
    matches = list(scan(config['apps']['http']['servers']))
    check(len(matches) == 2 and {host for host, _ in matches} == {'gateway.nexus-reach.com', '47.97.97.89'},
          'Unexpected Gateway reverse proxy topology')
    return tuple(proxy for _, proxy in matches)


def check_fixed_resolver(marker, active, addresses):
    if startup := marker.get('fixedResolverStartupReceipt'):
        from gateway_explicit_resolver_plan import verify_startup_resolver
        from gateway_stage_fixed_resolver import addresses as lookup

        receipt = json.loads(Path(startup).read_bytes())
        check(receipt.get('startupWritten') is True, 'Persistent resolver startup proof was not applied')
        resolver = verify_startup_resolver(marker, inspect(marker['caddy']), active, receipt)
        check(set(lookup(marker['caddy'], resolver, 'new-api')) == {ip for ip, _ in addresses},
              'Live DNS answers do not match the recorded pool')
        return resolver
    resolver_ips = []
    dns_dir = Path(marker['dnsConfig'])
    proxies = gateway_proxies(json.loads(active))
    for proxy in proxies:
        resolver = proxy.get('transport', {}).get('resolver', {}).get('addresses')
        check(resolver and len(resolver) == 1 and re.fullmatch(r'172\.19\.0\.\d+:53', resolver[0]),
              'Gateway does not explicitly use its persistent private resolver')
        resolver_ips.append(resolver[0].split(':')[0])
        check(proxy.get('stream_close_delay', 0) >= 300_000_000_000, 'Missing stream grace period')
    check(len(set(resolver_ips)) == 1, 'Gateway proxies disagree on the private resolver')
    dns = inspect(marker['dns'])
    ep = dns['NetworkSettings']['Networks'][EDGE]
    check(dns['State']['Running'] and ep['IPAddress'] == resolver_ips[0] and
          (ep.get('IPAMConfig') or {}).get('IPv4Address') == resolver_ips[0] and
          dns['HostConfig']['RestartPolicy']['Name'] in ('always', 'unless-stopped'),
          'Private resolver is not a fixed automatic-restart container')
    check(any(m['Destination'] == '/config' and m['Type'] == 'bind' and not m['RW'] and
              Path(m['Source']) == dns_dir for m in dns['Mounts']), 'Private resolver uses a different DNS directory')
    query = docker('exec', marker['caddy'], 'nslookup', 'new-api', resolver_ips[0]).decode()
    answers = {row for row in re.findall(r'^Address:\s+(172\.19\.0\.\d+)(?:\s|$)', query, re.M) if row != resolver_ips[0]}
    check(answers == {ip for ip, _ in addresses}, 'Live DNS answers do not match the recorded pool')
    return resolver_ips[0]


def check_candidates(marker, first, second):
    assets = json.loads(ASSETS.read_bytes())
    indexes = json.loads(INDEXES.read_bytes())
    check(assets.get('imageId') == IMAGE and assets.get('assetCount') == 265 and indexes.get('revision') == REV,
          'Release-bound asset/index receipts do not apply')
    check_indexes()
    candidates = []
    for name, ip, path in zip(NAMES, NEW, (first, second), strict=True):
        receipt = json.loads(path.read_bytes())
        node = inspect(name)
        ident = receipt.get('candidateId', receipt.get('containerId'))
        evidence = {'containerId': ident, 'imageId': IMAGE, 'indexesReceipt': str(INDEXES), 'assetsReceipt': str(ASSETS)}
        check(receipt.get('ready') is True and not receipt.get('changedTraffic') and receipt.get('applied') is True and
              receipt.get('ip') == ip and prepared(marker, node, evidence) == ip,
              'Candidate receipt is missing or does not match the live container')
        ep = node['NetworkSettings']['Networks'][EDGE]
        check(node['State']['Running'] and node['RestartCount'] == 0 and isinstance(ep.get('IPAMConfig'), dict) and
              ep['IPAMConfig'].get('IPv4Address') == ip and node['HostConfig']['RestartPolicy']['Name'] == 'unless-stopped',
              'Candidate is missing a healthy fixed auto-restart endpoint')
        env = dict(e.split('=', 1) for e in node['Config']['Env'])
        check(env['OPS_DISTRIBUTOR_STATE_COALESCE'] == 'true' and env['NODE_TYPE'] == 'slave', 'Candidate role drifted')
        check(docker('exec', name, 'sha256sum', '/new-api').decode().split()[0] == BINARY, 'Candidate binary drifted')
        for path in ('/healthz', '/api/status'):
            docker('exec', marker['caddy'], 'curl', '-fsS', '--max-time', '3', f'http://{ip}:3000{path}')
        candidates.append(evidence)
    return candidates


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--first-receipt', type=Path, required=True)
    parser.add_argument('--second-receipt', type=Path, required=True)
    args = parser.parse_args()
    with ExitStack() as stack:
        for path in (DEPLOY / '.gateway-blue-green.lock', DEPLOY / '.ops-blue-green.lock', SPACE_LOCK):
            lock = stack.enter_context(path.open('rb'))
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        marker_bytes = MARKER.read_bytes()
        marker = json.loads(marker_bytes)
        check(marker['mode'] == 'private-dns' and marker['network'] == EDGE, 'Wrong deployment environment')
        dns_dir = Path(marker['dnsConfig'])
        weights = dns_dir / 'weights'
        old_weights = weights.read_bytes()
        current = old_weights.decode().splitlines()
        check(current == ['new-api', *[f'{ip} {w}' for ip, w in pool(0)]], 'Original Gateway pool is not unchanged at 50/50')
        caddy = inspect(marker['caddy'])
        active = docker('exec', marker['caddy'], 'wget', '-qO-', 'http://127.0.0.1:2019/config/')
        check(caddy['Id'] == marker['caddyId'], 'Ingress container identity changed')
        verify_cold_start(marker, caddy, active)
        candidate_evidence = check_candidates(marker, args.first_receipt, args.second_receipt)
        for color, ip in zip(('blue', 'green'), OLD, strict=True):
            check(prepared(marker, inspect(marker[color]), marker['prepared'][color]) == ip, 'Rollback pool identity changed')
        resolver = check_fixed_resolver(marker, active, pool(0))
        timer = subprocess.check_output(['systemctl', 'is-active', TIMER], timeout=3).strip()
        check(timer == b'active', 'Report checkpoint drainer is not active')
        for url in ('https://gateway.nexus-reach.com/api/status', 'https://gateway.nexus-reach.com/agency/readyz',
                    'https://ops.nexus-reach.com/healthz'):
            with urllib.request.urlopen(url, timeout=4) as response:
                check(response.status == 200, 'Public preflight failed')
        peak = check_headroom((str(RELEASE), str(dns_dir)))
        check((MARKER.read_bytes(), weights.read_bytes()) == (marker_bytes, old_weights), 'Release inputs changed during planning')
        print(json.dumps({'ready': True, 'readOnly': True, 'markerSha256': hashlib.sha256(marker_bytes).hexdigest(),
                          'currentPool': pool(0), 'rolloutStages': {share: pool(share) for share in STAGES},
                          'resolverIP': resolver, 'candidateCount': len(candidate_evidence), 'peakCPU': peak,
                          'finishedAt': time.time()}))


if __name__ == '__main__':
    raise SystemExit(main())
