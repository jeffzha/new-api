"""Run one bounded page of due domestic Gateway report checkpoints."""
import fcntl
import json
import os
from pathlib import Path
import re
import subprocess
import time

RELEASE = Path('/opt/new-api/releases/product-state-release-8583c94e')
IMAGE = 'sha256:84b0d3090ad7eab43961f0f904790b5b1abc9315e3c5bd519ae00eebcc921636'
SITE = 'gateway-production'
MOUNTS = ('/', '/data', '/var/lib/docker', '/var/lib/containerd')
DOCKER = '/usr/bin/docker'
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


def cpu_counter():
    values = list(map(int, Path('/proc/stat').read_text().splitlines()[0].split()[1:9]))
    return sum(values), values[3]+values[4]


def cpu_percent(a, b):
    if b[0] <= a[0]:
        return 100
    return round(100*(1-(b[1]-a[1])/(b[0]-a[0])), 2)


def disk_full(stat=os.statvfs):
    for path in MOUNTS:
        info = stat(path)
        used = info.f_blocks-info.f_bfree
        if 10*used >= 9*(used+info.f_bavail):
            return True
    return False


def due():
    query = '''BEGIN READ ONLY;
SET LOCAL statement_timeout='350ms'; SET LOCAL lock_timeout='75ms';
SELECT EXISTS (SELECT 1 FROM agency_hub_ops_state_checkpoints
 WHERE due_at_ms <= (extract(epoch FROM statement_timestamp())*1000)::bigint LIMIT 1);
COMMIT;'''
    result = subprocess.run([DOCKER,'exec','new-api-seedance-postgres-1','psql','-XwqAt','-v','ON_ERROR_STOP=1',
                             '-U','newapi','-d','newapi','-c',query], capture_output=True,timeout=2,check=True).stdout.strip()
    if result not in (b't',b'f'):
        raise RuntimeError('unexpected due probe response')
    return result==b't'


def run_once(command, read=cpu_counter, disk=disk_full, due_probe=due):
    a = read(); peak=0
    for _ in range(4):
        time.sleep(.25); b=read(); current=cpu_percent(a,b);a=b;peak=max(peak,current)
        if current>=75 or disk():
            return {'status':'admission-deferred','peakCpu':peak}
    if not due_probe():
        return {'status':'empty','peakCpu':peak,'emitted':0}
    b=read();peak=max(peak,cpu_percent(a,b));a=b
    if peak>=75 or disk():
        return {'status':'admission-deferred','peakCpu':peak}
    process=subprocess.Popen(command,stdin=subprocess.PIPE,stdout=subprocess.PIPE,stderr=subprocess.DEVNULL)
    reason=None
    started=time.monotonic()
    try:
        while process.poll() is None:
            time.sleep(.20);b=read();current=cpu_percent(a,b);a=b;peak=max(peak,current)
            if current>=85 or disk() or time.monotonic()-started>=2.5:
                reason='hard-limit-or-timeout';break
    finally:
        process.stdin.close()
        try:
            process.wait(2)
        except subprocess.TimeoutExpired:
            process.kill();process.wait(1)
    with process.stdout as output:
        result=output.read()
    counts=re.findall(rb'^snapshot_events_emitted=(\d+)\r?$',result,re.M)
    if reason:
        return {'status':reason,'peakCpu':peak,'emitted':None}
    if process.returncode or len(counts)!=1 or int(counts[0])>10:
        return {'status':'failed','peakCpu':peak,'emitted':None}
    return {'status':'ok','peakCpu':peak,'emitted':int(counts[0])}


def main():
    receipt=json.loads((RELEASE/'gateway-zero-1796831697839240326.json').read_text())
    if not (receipt['ready'] and receipt['imageId']==IMAGE):
        raise RuntimeError('required immutable candidate is not ready')
    node=receipt['id']
    if not re.fullmatch('[0-9a-f]{64}',node):
        raise RuntimeError('missing fixed executor identity')
    status=subprocess.check_output([DOCKER,'inspect','--format','{{.Image}} {{.State.Health.Status}}',node],timeout=2,text=True).strip()
    if status != IMAGE+' healthy':
        raise RuntimeError('exact drain container is unavailable')
    with Path('/opt/new-api/releases/product-sync-20261208/.space-maintenance.lock').open('a') as lock:
        try:
            fcntl.flock(lock,fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            print('{"status":"maintenance-deferred"}',flush=True)
            return 0
        result=run_once([DOCKER,'exec','-i',node,'/bin/sh','-c',SCRIPT])
    if result['status'] != 'empty':
        print(json.dumps(result),flush=True)
    return 1 if result['status'] in ('failed','hard-limit-or-timeout') else 0


if __name__=='__main__':
    try:
        code=main()
    except (OSError,RuntimeError,ValueError,KeyError,subprocess.SubprocessError):
        print('{"status":"preflight-failed"}',flush=True)
        code=1
    raise SystemExit(code)
