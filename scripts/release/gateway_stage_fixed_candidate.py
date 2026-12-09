"""Stage one immutable domestic capture slot, with no DNS or ingress changes."""
import argparse
from contextlib import ExitStack
import datetime
import fcntl
import hashlib
import http.client
import importlib.util
import json
import os
from pathlib import Path
import socket
import subprocess
import time
import urllib.request

from gateway_caddy_recovery import check_headroom, cpu_counter, durable_write, health
from gateway_pin_zero_candidate import BACKEND, DEPLOY, EDGE, INDEXES, MARKER, RELEASE, SPACE_LOCK, TARGET, require
from gateway_private_dns import docker, inspect, verify_cold_start

NAME = 'cn-gateway-state-8583c94e-capture-green'
IP = '172.19.0.44'
REV = '8583c94e8248170a510bc67a6bb3f4df11f70b1c'
IMAGE = 'sha256:84b0d3090ad7eab43961f0f904790b5b1abc9315e3c5bd519ae00eebcc921636'
BINARY = '17b1175b7148aafaa836da355e51fbb09b1bdbe271c3629f806b153cc7b36eea'
ASSETS = RELEASE / 'gateway-assets-auth-ready.json'
FIXTURE = Path('/opt/new-api/releases/cn-health-platform-1f666502d-20261125/fixture.private.json')
ASSET_TOOL = Path('/opt/new-api/releases/product-sync-20261208/gateway-static-assets.py')


def build_payload(config, runtime, name, image, edge, backend, address):
    result = {k: v for k, v in config.items() if k not in ('Hostname', 'Domainname', 'Image', 'Labels', 'Env')}
    env = dict(v.split('=', 1) for v in config['Env'])
    env['NODE_NAME'] = name
    if 'OPS_PUSH_RELEASE_OWNER' in env:
        env['OPS_PUSH_RELEASE_OWNER'] = name
    result.update(Image=image, Hostname=name, Env=[k+'='+v for k,v in env.items()],
                  Labels={**config['Labels'], 'release.scope': 'product-state-fixed-capture'})
    result['HostConfig'] = {**runtime, 'RestartPolicy': {'Name': 'unless-stopped', 'MaximumRetryCount': 0}}
    result['NetworkingConfig'] = {'EndpointsConfig': {backend: {}, edge: {'IPAMConfig': {'IPv4Address': address}}}}
    return result


def create_container(name, payload):
    class DockerConnection(http.client.HTTPConnection):
        def connect(self):
            self.sock = socket.socket(socket.AF_UNIX)
            self.sock.settimeout(self.timeout)
            self.sock.connect('/var/run/docker.sock')

    connection = DockerConnection('localhost', timeout=8)
    try:
        connection.request('POST', '/containers/create?name=' + name, json.dumps(payload).encode(),
                           headers={'Content-Type': 'application/json'})
        response = connection.getresponse()
        require(response.status == 201, f'Docker rejected the candidate: HTTP {response.status}')
        return json.loads(response.read(32_768))['Id']
    except (OSError, http.client.HTTPException):
        raise RuntimeError('Docker could not create the candidate') from None
    finally:
        connection.close()


def disk_live():
    for mount in ('/', '/data', '/var/lib/docker', '/var/lib/containerd', '/opt/tokenops/data'):
        fs = os.statvfs(mount)
        used = fs.f_blocks - fs.f_bfree
        reserve = (128 * 1024**2 + fs.f_frsize - 1) // fs.f_frsize
        require(10 * (used + reserve) < 9 * (used + fs.f_bavail), f'Insufficient headroom below 90%: {mount}')


def check_indexes():
    ready = json.loads(INDEXES.read_bytes())
    require(ready['revision'] == REV and ready['database'] == 'domestic-product/newapi/public'
            and ready['ready'] and ready['stateIndexValidReady'], 'Missing release-bound index proof')
    sql = '''BEGIN READ ONLY;
SET LOCAL lock_timeout = '100ms'; SET LOCAL statement_timeout = '700ms';
SELECT c.relname, i.indisvalid, i.indisready, pg_get_indexdef(i.indexrelid)
FROM pg_index i JOIN pg_class c ON c.oid=i.indexrelid
JOIN pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname='public' AND c.relname IN
('agency_hub_ops_stat_checkpoints_pkey','agency_hub_ops_state_checkpoints_pkey','idx_agency_ops_stat_due','idx_agency_ops_state_due')
ORDER BY 1;
COMMIT;'''
    current = docker('exec', 'new-api-seedance-postgres-1', 'psql', '-XwqAt', '-v', 'ON_ERROR_STOP=1',
                     '-U', 'newapi', '-d', 'newapi', '-c', sql).decode().splitlines()
    require(current == ready['catalog'], 'Checkpoint index catalog drifted')


def direct_auth():
    sql = """BEGIN READ ONLY; SET LOCAL statement_timeout = '700ms'; SET LOCAL lock_timeout = '100ms';
SELECT u.id,u.status,u.quota > 0,t.id,t.status,NOT t.unlimited_quota,t.remain_quota > 0,
(t.expired_time=-1 OR t.expired_time > extract(epoch from now())),(c.value::jsonb->>'token_id')::int=t.id
FROM users u JOIN tokens t ON t.user_id=u.id AND t.deleted_at IS NULL
JOIN model_health_configs c ON c.id='auto-templates' WHERE u.id=273 AND t.id=291 AND u.deleted_at IS NULL;
COMMIT;"""
    approved = docker('exec', 'new-api-seedance-postgres-1', 'psql', '-XwqAt', '-v', 'ON_ERROR_STOP=1',
                      '-U', 'newapi', '-d', 'newapi', '-c', sql).strip()
    require(approved == b'273|1|t|291|1|t|t|t|t', 'Model health test identity is not eligible')
    fixture = json.loads(FIXTURE.read_bytes())
    require(fixture['user_id'] == 273 and fixture['token_id'] == 291, 'Unexpected retained smoke identity')
    request = urllib.request.Request('http://' + IP + ':3000/v1/api-key/info',
                                     headers={'Authorization': 'Bearer ' + fixture['key']})
    with urllib.request.urlopen(request, timeout=4) as response:
        require(response.status == 200, 'Candidate API Key info smoke check failed')
        payload = json.load(response)
        require(payload.get('success') is True and payload.get('data', {}).get('id') == 291,
                'Candidate API Key response did not match the dedicated identity')


def check_assets(node_id, receipt):
    spec = importlib.util.spec_from_file_location('gateway_release_assets', ASSET_TOOL)
    tool = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(tool)
    manifest = json.loads(Path(receipt['manifest']).read_bytes())
    require(manifest['release'] == REV and len(manifest['files']) == receipt['assetCount'],
            'Archive manifest does not match the candidate image')
    html = docker('exec', node_id, 'wget', '-qO-', 'http://127.0.0.1:3000/').decode()
    require(tool.entries(html) == manifest['entries'], 'Candidate frontend does not match the published image archive')


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--expect-marker')
    parser.add_argument('--apply', action='store_true')
    args = parser.parse_args()
    with ExitStack() as stack:
        for path in (DEPLOY / '.gateway-blue-green.lock', DEPLOY / '.ops-blue-green.lock', SPACE_LOCK):
            lock = stack.enter_context(path.open('rb'))
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        contents = MARKER.read_bytes()
        marker_sha = hashlib.sha256(contents).hexdigest()
        marker = json.loads(contents)
        require(marker['mode'] == 'private-dns' and marker['network'] == EDGE and NAME not in (marker['blue'], marker['green']),
                'Incorrect live pool for candidate preparation')
        root = Path(marker['dnsConfig'])
        files = [root/'hosts', root/'weights']
        dns = [p.read_bytes() for p in files]
        require(all(IP.encode() not in raw.split() for raw in dns), 'Candidate address is already routed')
        caddy = inspect(marker['caddy'])
        active = docker('exec', marker['caddy'], 'wget', '-qO-', 'http://127.0.0.1:2019/config/')
        require(caddy['Id'] == marker['caddyId'] and IP.encode() not in active and NAME.encode() not in active,
                'Candidate address or name is already in Caddy')
        verify_cold_start(marker, caddy, active)
        green = json.loads(docker('network', 'inspect', EDGE))[0]
        require(IP not in {ep['IPv4Address'].split('/')[0] for ep in green['Containers'].values()}, 'Fixed edge address is already used')
        require(NAME not in docker('ps', '-a', '--format', '{{.Names}}').decode().splitlines(), 'Candidate already exists')
        old = inspect(TARGET)
        config, runtime = old['Config'], old['HostConfig']
        env = dict(v.split('=', 1) for v in config['Env'])
        require(old['Image'] == IMAGE and config['Labels']['org.opencontainers.image.revision'] == REV and
                old['State']['Health']['Status'] == 'healthy' and docker('exec', TARGET, 'sha256sum', '/new-api').split()[0].decode() == BINARY,
                'Source is not the previously checked capture binary')
        require(runtime['NetworkMode'] == BACKEND and runtime['NanoCpus'] == 10**9 and runtime['Memory'] == 2**31 and
                not (runtime['PortBindings'] or runtime['Privileged'] or runtime['PublishAllPorts']) and
                set(old['NetworkSettings']['Networks']) == {EDGE, BACKEND} and
                not any(m['Destination'] == '/new-api' for m in old['Mounts']), 'Unexpected source container resources or networks')
        flags = {'NODE_TYPE': 'slave', 'OPS_DISTRIBUTOR_STATE_COALESCE': 'true', 'OPS_DISTRIBUTOR_EVENTS_ENABLED': 'true',
                 'OPS_AGENCY_COMMANDS_ENABLED': 'false', 'OPS_BRIDGE_ENABLED': 'false', 'MODEL_HEALTH_WORKER_ENABLED': 'false',
                 'OPS_CN_HISTORY_SCAN_ENABLED': 'false'}
        require(all(env.get(k) == v for k,v in flags.items()), 'Source role no longer matches the tested candidate')
        check_indexes()
        asset = json.loads(ASSETS.read_bytes())
        require(asset['ready'] and asset['imageId'] == IMAGE and asset['assetCount'] == 265, 'Missing immutable image asset verification')
        result = {'ready': True, 'applied': False, 'name': NAME, 'ip': IP, 'imageId': IMAGE, 'markerSha256': marker_sha,
                  'changedTraffic': False}
        if not args.apply:
            print(json.dumps(result))
            return
        require(args.expect_marker == marker_sha, 'Use the marker hash from a fresh inspection')
        health()
        disk_live()
        peak = check_headroom((str(RELEASE), str(root)))
        payload = build_payload(config, runtime, NAME, IMAGE, EDGE, BACKEND, IP)
        node_id = create_container(NAME, payload)
        try:
            peak = max(peak, check_headroom((str(RELEASE), str(root))))
            docker('start', node_id)
            begin = time.monotonic()
            a, idle = cpu_counter()
            while time.monotonic() - begin < 45:
                time.sleep(.5)
                b, end_idle = cpu_counter()
                pressure = 100 * (1-(end_idle-idle)/(b-a)) if b>a else 100
                a, idle = b, end_idle
                peak = max(pressure, peak)
                require(pressure < 85, '85% CPU ceiling during candidate startup')
                disk_live()
                node = inspect(node_id)
                require(node['State']['Running'] and not node['RestartCount'], 'Candidate exited during startup')
                if node['State'].get('Health', {}).get('Status') == 'healthy':
                    break
            else:
                raise RuntimeError('Candidate readiness timed out')
            conn = node['NetworkSettings']['Networks'][EDGE]
            require(node['Image'] == IMAGE and conn['IPAddress'] == IP and conn['IPAMConfig']['IPv4Address'] == IP and
                    node['HostConfig']['RestartPolicy']['Name'] == 'unless-stopped', 'Candidate identity did not persist')
            require(docker('exec', node_id, 'sha256sum', '/new-api').split()[0].decode() == BINARY, 'Candidate binary mismatch')
            for route in ('/api/status', '/healthz'):
                docker('exec', marker['caddy'], 'curl', '-fsS', '--max-time', '4', 'http://' + IP + ':3000' + route)
            direct_auth()
            check_assets(node_id, asset)
            check_indexes()
            health()
            require(MARKER.read_bytes() == contents and [p.read_bytes() for p in files] == dns, 'Routing changed while staging')
            result.update(applied=True, zeroTraffic=True, containerId=node_id, peakCPU=round(peak, 2),
                          authenticatedRead=True, paidCalls=0, assetsReceipt=str(ASSETS), indexesReceipt=str(INDEXES),
                          at=datetime.datetime.now(datetime.timezone.utc).isoformat())
            receipt = RELEASE / f'gateway-fixed-green-{time.time_ns()}.json'
            durable_write(receipt, json.dumps(result).encode())
        except (OSError, ValueError, KeyError, RuntimeError, subprocess.SubprocessError):
            # This operation has never changed DNS. Leave an inspectable stopped
            # candidate, retaining its exact logs and untouched shared mounts.
            current = inspect(node_id)
            if current['State']['Running']:
                docker('stop', '--time', '8', node_id)
            raise
        print(json.dumps({**result, 'receipt': str(receipt)}))


if __name__ == '__main__':
    raise SystemExit(main())
