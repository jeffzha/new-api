"""Gradually promote the two prepared snapshot slots; restore the old pool on failure."""
import argparse
from concurrent.futures import ThreadPoolExecutor
from contextlib import ExitStack
from datetime import datetime, timezone
import fcntl
import json
import os
from pathlib import Path
import re
import signal
import subprocess
import time
import urllib.request

from gateway_capture_plan import OLD, NAMES, TIMER, check_candidates, check_fixed_resolver, pool
from gateway_caddy_recovery import check_headroom, cpu_counter, durable_write, read_active, sha, stable_file
from gateway_pin_zero_candidate import DEPLOY, MARKER, RELEASE, SPACE_LOCK, require
from gateway_private_dns import atomic, docker, inspect, prepared, verify_cold_start, write_gateway_pool
from gateway_stage_fixed_candidate import IMAGE, REV, direct_auth, disk_live


URLS = ('https://gateway.nexus-reach.com/api/status', 'https://gateway.nexus-reach.com/agency/readyz',
        'https://ops.nexus-reach.com/healthz')
OLD_VERSION = 'sync-3bae4605e'
NEW_VERSION = 'sync-state-8583c94e'
OPS_SLOTS = ('tokenops-wallet-9fbe7f8b-blue', 'tokenops-wallet-9fbe7f8b-green')
ERROR = re.compile(r'\|\s*(?:500|502|503)\s*\||no upstreams available|panic:|fatal error:|cpu usage too high', re.I)


def now():
    return datetime.now(timezone.utc).isoformat()


def interrupted(*_):
    raise SystemExit('Rollout interrupted')


def probe(url):
    started = time.monotonic()
    with urllib.request.urlopen(url, timeout=2.5) as response:
        version = json.load(response).get('data', {}).get('version') if url == URLS[0] else None
        return response.status, round((time.monotonic() - started) * 1000), version


def errors(name, since):
    p = subprocess.run(['docker', 'logs', '--since', since, '--tail', '400', name],
                       capture_output=True, timeout=4, check=True)
    rows = (p.stdout + p.stderr).decode(errors='replace').splitlines()
    require(len(rows) < 400, 'Log observation reached its limit for ' + name)
    count = 0
    for row in rows:
        if ERROR.search(re.sub(r'\x1b\[[0-9;]+m', '', row)):
            count += 1
            continue
        try:
            obj = json.loads(row)
        except ValueError:
            continue
        if isinstance(obj, dict) and obj.get('status') in (500, 502, 503):
            if name != 'new-api-seedance-caddy-1' or obj.get('request', {}).get('host') in (
                    'gateway.nexus-reach.com', 'ops.nexus-reach.com', 'agency.nexus-reach.com', '47.97.97.89'):
                count += 1
    return count


def db_summary():
    q = "BEGIN READ ONLY; SET LOCAL statement_timeout='700ms'; SET LOCAL lock_timeout='100ms'; "
    common = "SELECT count(*) FROM pg_stat_activity WHERE wait_event_type='Lock' AND datname=current_database(); "
    gate = 'SELECT count(*) FROM (SELECT 1 FROM agency_hub_ops_state_checkpoints LIMIT 31) s; '
    specs = (('new-api-seedance-postgres-1', 'newapi', common + gate), ('tokenops-pg', 'ops', common))
    with ThreadPoolExecutor(2) as worker:
        jobs = [worker.submit(docker, 'exec', box, 'psql', '-XwqAt', '-v', 'ON_ERROR_STOP=1', '-U', db, '-d', db,
                              '-c', q + sql + 'COMMIT;') for box, db, sql in specs]
        a, b = (tuple(map(int, job.result().splitlines())) for job in jobs)
    return (a[0], b[0]), a[1]


def validate_probes(batch):
    require(all(code == 200 and ms < 1000 for code, ms, _ in batch), 'Public health or latency regressed')
    require(batch[0][2] in (OLD_VERSION, NEW_VERSION), 'Public gateway returned an unexpected revision')
    return batch[0][2]


def wait_stage(share, seconds, names, evidence, probes, save, prior_check=None):
    start = time.monotonic()
    last = cpu_counter()
    next_check = start
    since = prior_check or now()
    stage = {'share': share, 'startedAt': since, 'versions': {}, 'cpuSamples': [], 'maxProbeMs': 0,
             'maxCheckpoints': 0, 'warning75': False}
    evidence['stages'].append(stage)
    waiting = False
    while time.monotonic() - start < seconds:
        disk_live()
        time.sleep(.5)
        end = cpu_counter()
        cpu = round(100 * (1 - (end[1] - last[1]) / (end[0] - last[0])), 2) if end[0] > last[0] else 100
        last = end
        stage['cpuSamples'].append(cpu)
        require(cpu < 85, '85% host CPU: restoring the old pool')
        stage['warning75'] |= cpu >= 75
        if time.monotonic() < next_check:
            continue
        next_check = time.monotonic() + 4
        window_end = now()
        observations = [probes.submit(probe, url) for url in URLS]
        logs = [probes.submit(errors, name, since) for name in names]
        batch = [x.result() for x in observations]
        version = validate_probes(batch)
        stage['maxProbeMs'] = max(stage['maxProbeMs'], *(item[1] for item in batch))
        if time.monotonic() - start >= 3:
            stage['versions'][version] = 1 + stage['versions'].get(version, 0)
            require(share != 100 or version == NEW_VERSION, 'Old slot still handles new requests at full promotion')
        error_counts = {n: job.result() for n, job in zip(names, logs, strict=True)}
        evidence['lastErrorCounts'] = error_counts
        require(not any(error_counts.values()), 'New API or ingress error in the release window')
        since = window_end
        locks, checkpoints = db_summary()
        stage['maxCheckpoints'] = max(stage['maxCheckpoints'], checkpoints)
        require(checkpoints < 31, 'Snapshot checkpoint queue is growing')
        require(not (waiting and any(locks)), 'Repeated database lock waiting')
        waiting = any(locks)
        save()
    tail_errors = {name: count for name, count in zip(names, probes.map(lambda name: errors(name, since), names), strict=True)}
    evidence['lastErrorCounts'] = tail_errors
    require(not any(tail_errors.values()), 'New API or ingress error at the end of the release window')
    require(share == 0 or stage['versions'].get(NEW_VERSION), 'No public request reached the new version')
    stage['finishedAt'] = now()
    return stage


def main():
    ap = argparse.ArgumentParser(description=__doc__)
    ap.add_argument('--marker-sha256', required=True)
    ap.add_argument('--first-receipt', required=True, type=Path)
    ap.add_argument('--second-receipt', required=True, type=Path)
    ap.add_argument('--max-share', type=int, choices=(5, 20, 50, 80, 100), default=5)
    args = ap.parse_args()
    os.umask(0o077)
    with ExitStack() as stack:
        for path in (DEPLOY / '.gateway-blue-green.lock', DEPLOY / '.ops-blue-green.lock', SPACE_LOCK):
            lock = stack.enter_context(path.open('rb'))
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        marker_meta, raw_marker = stable_file(MARKER)
        require(sha(raw_marker) == args.marker_sha256, 'Use the current read-only rollout receipt')
        marker = json.loads(raw_marker)
        caddy, active = inspect(marker['caddy']), read_active()
        require(marker['caddyId'] == caddy['Id'] and marker.get('fixedResolverStartupReceipt'), 'Gateway recovery changed')
        verify_cold_start(marker, caddy, active)
        check_fixed_resolver(marker, active, pool(0))
        candidates = check_candidates(marker, args.first_receipt, args.second_receipt)
        for color, ip in zip(('blue', 'green'), OLD, strict=True):
            require(prepared(marker, inspect(marker[color]), marker['prepared'][color]) == ip, 'Old pool drifted')
        direct_auth()
        require(subprocess.check_output(['systemctl', 'is-active', TIMER], timeout=4).strip() == b'active', 'Checkpoint drain inactive')
        dns = Path(marker['dnsConfig'])
        hosts, weights = dns / 'hosts', dns / 'weights'
        old_hosts, old_weights = hosts.read_text(), weights.read_text()
        require(old_weights.splitlines() == ['new-api', *[f'{ip} {w}' for ip, w in pool(0)]], 'Old traffic pool changed')
        names = (marker['caddy'], marker['blue'], marker['green'], *NAMES, *OPS_SLOTS)
        path = RELEASE / f'durable-capture-{time.time_ns()}.json'
        evidence = {'at': now(), 'stages': [], 'switched': False, 'passed': False, 'oldHosts': old_hosts,
                    'oldWeights': old_weights, 'markerSha256': sha(raw_marker), 'targets': NAMES}

        def save():
            atomic(path, json.dumps(evidence, indent=2), metadata=path.stat())

        durable_write(path, json.dumps(evidence).encode())
        signal.signal(signal.SIGTERM, interrupted)
        signal.signal(signal.SIGHUP, interrupted)
        with ThreadPoolExecutor(6) as probes:
            try:
                wait_stage(0, 12, names, evidence, probes, save)
                for share in (5, 20, 50, 80, 100):
                    if share > args.max_share:
                        break
                    require(not evidence['stages'][-1]['warning75'], '75% CPU warning: cannot add traffic share')
                    disk_live()
                    check_headroom((str(RELEASE), str(dns)))
                    require(MARKER.read_bytes() == raw_marker and read_active() == active, 'Ingress changed outside rollout')
                    changed = evidence['stages'][-1]['finishedAt']
                    evidence['switched'] = True
                    save()
                    write_gateway_pool(dns, pool(share), OLD[1])
                    time.sleep(2)
                    check_fixed_resolver(marker, active, pool(share))
                    wait_stage(share, 150 if share == 5 else 90 if share < 100 else 120,
                               names, evidence, probes, save, changed)
                if args.max_share == 100:
                    check_fixed_resolver(marker, active, pool(100))
                    require(MARKER.read_bytes() == raw_marker and read_active() == active, 'Ingress changed before promotion')
                    forward = {**marker, 'blue': NAMES[0], 'green': NAMES[1], 'revision': REV, 'imageId': IMAGE,
                               'image': inspect(NAMES[0])['Config']['Image'], 'at': now(),
                               'prepared': dict(zip(('blue', 'green'), candidates, strict=True)),
                               'captureRollbackPool': {'blue': marker['blue'], 'green': marker['green'],
                                                       'prepared': marker['prepared'], 'revision': marker['revision']},
                               'captureRolloutReceipt': str(path)}
                    evidence['oldMarkerSha256'] = sha(raw_marker)
                    durable_write(path.with_suffix('.marker-before.json'), raw_marker)
                    durable_write(MARKER, (json.dumps(forward, indent=2) + '\n').encode(), marker_meta, existing=raw_marker)
                    evidence['promotedMarkerSha256'] = sha(MARKER.read_bytes())
                evidence['passed'] = True
            except BaseException as ex:
                evidence['stopReason'] = str(ex) or type(ex).__name__
                raise
            finally:
                try:
                    if evidence['switched'] and (not evidence['passed'] or args.max_share < 100):
                        # Restore the exact previous files; leave all instances alive
                        # so existing streams can finish naturally.
                        atomic(weights, old_weights, metadata=weights.stat())
                        atomic(hosts, old_hosts, metadata=hosts.stat())
                        if evidence.get('promotedMarkerSha256') == sha(MARKER.read_bytes()):
                            current, body = stable_file(MARKER)
                            durable_write(MARKER, raw_marker, current, existing=body)
                        evidence['rollbackWritten'] = (hosts.read_text(), weights.read_text()) == (old_hosts, old_weights)
                        time.sleep(3)
                        evidence['rollbackObserved'] = validate_probes(list(probes.map(probe, URLS))) == OLD_VERSION
                        require(evidence['rollbackObserved'], 'Could not observe the rollback pool')
                except Exception as ex:
                    evidence['passed'] = False
                    evidence['rollbackError'] = type(ex).__name__
                    raise
                finally:
                    evidence['finishedAt'] = now()
                    save()
                    print(json.dumps({'receipt': str(path), 'passed': evidence['passed'],
                                      'stages': [s['share'] for s in evidence['stages']],
                                      'rolledBack': evidence.get('rollbackWritten', False),
                                      'stopReason': evidence.get('stopReason')}), flush=True)


if __name__ == '__main__':
    main()
