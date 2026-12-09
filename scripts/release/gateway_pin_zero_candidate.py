"""Pin the verified zero-traffic report candidate's edge address without restarting it."""
import argparse
from contextlib import ExitStack
import datetime
import fcntl
import hashlib
import json
import os
from pathlib import Path
import subprocess
import time

from gateway_caddy_recovery import check_headroom, durable_write, health, verify_persisted
from gateway_private_dns import docker, inspect


DEPLOY = Path('/opt/new-api/deploy')
RELEASE = Path('/opt/new-api/releases/product-state-release-8583c94e')
SPACE_LOCK = Path('/opt/new-api/releases/product-sync-20261208/.space-maintenance.lock')
MARKER = DEPLOY / 'releases/gateway-routing-mode.json'
SOURCE = RELEASE / 'gateway-capture-zero-1796834667734201142.json'
INDEXES = RELEASE / 'state-indexes-1796831430864817841.json'
EXECUTOR = RELEASE / 'gateway-zero-1796831697839240326.json'
TARGET = 'cn-gateway-state-8583c94e-capture'
EDGE = 'new-api-seedance_edge'
BACKEND = 'new-api-seedance_backend'
EDGE_IP = '172.19.0.19'


def require(condition, explanation):
    if not condition:
        raise ValueError(explanation)


def identity(node):
    return (node['Id'], node['State']['Pid'], node['State']['StartedAt'], node['RestartCount'],
            node['NetworkSettings']['Networks'][BACKEND]['IPAddress'])


def check_no_inbound(pid):
    state = subprocess.check_output(['nsenter', '-t', str(pid), '-n', 'ss', '-Htn', 'state', 'established',
                                     '( sport = :3000 )'], timeout=3)
    require(not state, 'Candidate still has active connections')


def fixed(node):
    endpoint = node['NetworkSettings']['Networks'][EDGE]
    return endpoint['IPAddress'] == EDGE_IP and (endpoint.get('IPAMConfig') or {}).get('IPv4Address') == EDGE_IP


def pin_network(node_id, edge, ip, run=docker):
    run('network', 'disconnect', edge, node_id)
    try:
        run('network', 'connect', '--ip', ip, edge, node_id)
    except (OSError, subprocess.SubprocessError):
        # This node was verified to have zero traffic. Restore its edge link if
        # the daemon could not pin it; do not touch any serving endpoint.
        run('network', 'connect', edge, node_id)
        raise


def check_candidate(caddy):
    for path in ('/api/status', '/healthz'):
        docker('exec', caddy, 'curl', '-fsS', '--max-time', '4', f'http://{EDGE_IP}:3000{path}')


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--expect-marker')
    parser.add_argument('--apply', action='store_true')
    args = parser.parse_args()
    with ExitStack() as stack:
        for path in (DEPLOY / '.gateway-blue-green.lock', DEPLOY / '.ops-blue-green.lock', SPACE_LOCK):
            lock = stack.enter_context(path.open('rb'))
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        marker_bytes = MARKER.read_bytes()
        marker = json.loads(marker_bytes)
        marker_sha = hashlib.sha256(marker_bytes).hexdigest()
        expected = json.loads(SOURCE.read_bytes())
        indexes = json.loads(INDEXES.read_bytes())
        executor = json.loads(EXECUTOR.read_bytes())
        require(marker['mode'] == 'private-dns' and marker['network'] == EDGE and
                expected['ready'] and expected['zeroTraffic'] and expected['capture'] and expected['container'] == TARGET,
                'Incorrect environment or zero-traffic candidate receipt')
        require(indexes['ready'] and indexes['stateIndexValidReady'] and indexes['database'] == 'domestic-product/newapi/public',
                'Report checkpoint index prerequisites are not ready')
        require(TARGET not in (marker['blue'], marker['green'], marker['fallback']) and executor['name'] != TARGET,
                'Candidate is already in a serving or executor role')
        node = inspect(TARGET)
        start = identity(node)
        hosts = Path(marker['dnsConfig']) / 'hosts'
        weights = hosts.with_name('weights')
        dns = (hosts.read_bytes(), weights.read_bytes())
        require(all(EDGE_IP.encode() not in raw.split() for raw in dns), 'Candidate is in private DNS')
        caddy = inspect(marker['caddy'])
        active = docker('exec', marker['caddy'], 'wget', '-qO-', 'http://127.0.0.1:2019/config/')
        require(caddy['Id'] == marker['caddyId'] and hashlib.sha256(active.strip()).hexdigest() == marker['caddyConfigSha256']
                and EDGE_IP.encode() not in active and TARGET.encode() not in active, 'Active ingress changed or includes candidate')
        verify_persisted(caddy, active, json.loads(Path(marker['caddyStartupRecoveryReceipt']).read_bytes()))
        require(node['Id'] == expected['id'] and node['Image'] == expected['image'] and
                node['State'].get('Health', {}).get('Status') == 'healthy' and node['State']['Running'] and
                node['NetworkSettings']['Networks'][EDGE]['IPAddress'] == EDGE_IP and
                node['HostConfig']['NetworkMode'] == BACKEND and not node['HostConfig']['PortBindings'],
                'Unexpected candidate identity or network topology')
        check_no_inbound(start[1])
        result = {'ready': True, 'applied': False, 'ip': EDGE_IP, 'candidateId': node['Id'], 'markerSha256': marker_sha,
                  'currentStatic': fixed(node), 'currentRestartPolicy': node['HostConfig']['RestartPolicy']['Name']}
        if not args.apply:
            print(json.dumps(result))
            return
        require(args.expect_marker == marker_sha, 'Use the marker hash from a fresh inspection')
        require(not fixed(node) and result['currentRestartPolicy'] == 'no', 'Candidate has already been modified')
        health()
        check_candidate(marker['caddy'])
        peak = check_headroom((str(RELEASE), str(DEPLOY), str(hosts.parent)))
        require(MARKER.read_bytes() == marker_bytes and (hosts.read_bytes(), weights.read_bytes()) == dns and
                identity(inspect(TARGET)) == start, 'Routing or candidate identity changed before pin')
        check_no_inbound(start[1])
        pin_network(node['Id'], EDGE, EDGE_IP)
        current = inspect(TARGET)
        require(fixed(current) and identity(current) == start, 'Pin did not preserve the candidate process/backend')
        peak = max(peak, check_headroom((str(RELEASE), str(DEPLOY), str(hosts.parent))))
        docker('update', '--restart', 'unless-stopped', node['Id'])
        current = inspect(TARGET)
        require(fixed(current) and identity(current) == start and
                current['HostConfig']['RestartPolicy']['Name'] == 'unless-stopped', 'Restart policy or fixed address did not persist')
        require(MARKER.read_bytes() == marker_bytes and (hosts.read_bytes(), weights.read_bytes()) == dns and
                inspect(executor['id'])['State'].get('Health', {}).get('Status') == 'healthy', 'Routing or report executor changed')
        check_candidate(marker['caddy'])
        health()
        result.update(applied=True, peakCPU=peak, dnsUnchanged=True, processUnchanged=True, restartPolicy='unless-stopped',
                      at=datetime.datetime.now(datetime.timezone.utc).isoformat())
        path = RELEASE / f'gateway-fixed-capture-{time.time_ns()}.json'
        durable_write(path, json.dumps(result).encode())
        print(json.dumps({**result, 'receipt': str(path)}))


if __name__ == '__main__':
    raise SystemExit(main())
