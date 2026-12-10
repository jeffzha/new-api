"""Drain one bounded domestic report page using the verified current Gateway pool."""
import argparse
import fcntl
import json
import os
from pathlib import Path
import re
import subprocess
import time

from gateway_private_dns import preparation

DOCKER = '/usr/bin/docker'
MOUNTS = ('/', '/data', '/var/lib/docker', '/var/lib/containerd')
SCRIPT = '''
exec 3<&0
/usr/bin/timeout --kill-after=.3s 1.4s /usr/bin/nice -n 15 /agency-stats-prepare -log-dir= -flush-states-for=gateway-production </dev/null &
work=$!
( IFS= read -r unused || :; kill -TERM "$work" 2>/dev/null || : ) <&3 &
watch=$!
wait "$work"
status=$?
kill -TERM "$watch" 2>/dev/null || :
wait "$watch" 2>/dev/null || :
exit "$status"
'''


def inspect(name):
    return json.loads(subprocess.check_output([DOCKER, 'inspect', name], stderr=subprocess.DEVNULL, timeout=2))[0]


def executor(marker):
    if marker['mode'] != 'private-dns' or marker.get('snapshotSite') != 'gateway-production':
        raise ValueError('Domestic snapshot executor is not explicitly configured')
    failures = []
    for color in ('blue', 'green'):
        try:
            candidate = preparation(marker, color)
            node = inspect(marker[color])
            if not re.fullmatch('[0-9a-f]{64}', candidate['containerId']):
                raise ValueError('Full container identity is required')
            if (node['Id'] != candidate['containerId'] or node['Image'] != candidate['imageId']
                    or not node['State']['Running'] or node['State'].get('Health', {}).get('Status') != 'healthy'):
                raise ValueError('Prepared executor changed or is unhealthy')
            for kind in ('assets', 'indexes'):
                receipt = json.loads(Path(candidate[kind + 'Receipt']).read_text())
                if receipt.get('ready') is not True or receipt.get('revision') != marker['revision']:
                    raise ValueError('Current release preparation is not ready')
            values = dict(value.split('=', 1) for value in node['Config']['Env'] if '=' in value)
            if (values.get('OPS_GATEWAY_ID') != marker['snapshotSite']
                    or values.get('OPS_DISTRIBUTOR_EVENTS_ENABLED') != 'true'):
                raise ValueError('Executor capture identity differs from the regional site')
            return node['Id']
        except (OSError, ValueError, KeyError, subprocess.SubprocessError):
            failures.append(color)
    raise ValueError('No verified current executor: ' + ','.join(failures))


def cpu_counter():
    values = list(map(int, Path('/proc/stat').read_text().splitlines()[0].split()[1:9]))
    return sum(values), values[3] + values[4]


def cpu_percent(a, b):
    return 100 if b[0] <= a[0] else round(100 * (1 - (b[1] - a[1]) / (b[0] - a[0])), 2)


def disk_full():
    for path in MOUNTS:
        info = os.statvfs(path)
        used = info.f_blocks - info.f_bfree
        if 10 * used >= 9 * (used + info.f_bavail):
            return True
    return False


def due():
    query = '''BEGIN READ ONLY;
SET LOCAL statement_timeout='350ms'; SET LOCAL lock_timeout='75ms';
SELECT EXISTS (SELECT 1 FROM agency_hub_ops_state_checkpoints
 WHERE due_at_ms <= (extract(epoch FROM statement_timestamp())*1000)::bigint LIMIT 1);
COMMIT;'''
    result = subprocess.run([DOCKER, 'exec', 'new-api-seedance-postgres-1', 'psql', '-XwqAt',
                             '-v', 'ON_ERROR_STOP=1', '-U', 'newapi', '-d', 'newapi', '-c', query],
                            capture_output=True, timeout=2, check=True).stdout.strip()
    if result not in (b't', b'f'):
        raise ValueError('Unexpected checkpoint probe result')
    return result == b't'


def run_once(command, read=cpu_counter, disk=disk_full, due_probe=due):
    previous = read()
    peak = 0
    for _ in range(4):
        time.sleep(.25)
        current = read()
        peak = max(peak, cpu_percent(previous, current))
        previous = current
        if peak >= 75 or disk():
            return {'status': 'admission-deferred', 'peakCpu': peak}
    if not due_probe():
        return {'status': 'empty', 'peakCpu': peak, 'emitted': 0}
    current = read()
    peak = max(peak, cpu_percent(previous, current))
    previous = current
    if peak >= 75 or disk():
        return {'status': 'admission-deferred', 'peakCpu': peak}
    process = subprocess.Popen(command, stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL)
    reason = None
    started = time.monotonic()
    try:
        while process.poll() is None:
            time.sleep(.20)
            current = read()
            peak = max(peak, cpu_percent(previous, current))
            previous = current
            if peak >= 85 or disk() or time.monotonic() - started >= 2.5:
                reason = 'hard-limit-or-timeout'
                break
    finally:
        process.stdin.close()
        try:
            process.wait(2)
        except subprocess.TimeoutExpired:
            process.kill()
            process.wait(1)
    with process.stdout as output:
        result = output.read()
    counts = re.findall(rb'^snapshot_events_emitted=(\d+)\r?$', result, re.M)
    if reason:
        return {'status': reason, 'peakCpu': peak, 'emitted': None}
    if process.returncode or len(counts) != 1 or int(counts[0]) > 10:
        return {'status': 'failed', 'peakCpu': peak, 'emitted': None}
    return {'status': 'ok', 'peakCpu': peak, 'emitted': int(counts[0])}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--marker', type=Path, required=True)
    parser.add_argument('--lock', type=Path, required=True)
    args = parser.parse_args()
    with args.lock.open('a') as lock:
        try:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            print('{"status":"maintenance-deferred"}', flush=True)
            return 0
        node = executor(json.loads(args.marker.read_text()))
        result = run_once([DOCKER, 'exec', '-i', node, '/bin/sh', '-c', SCRIPT])
    if result['status'] != 'empty':
        print(json.dumps(dict(result, executorId=node)), flush=True)
    return 1 if result['status'] in ('failed', 'hard-limit-or-timeout') else 0


if __name__ == '__main__':
    try:
        code = main()
    except (OSError, ValueError, KeyError, subprocess.SubprocessError):
        print('{"status":"preflight-failed"}', flush=True)
        code = 1
    raise SystemExit(code)
