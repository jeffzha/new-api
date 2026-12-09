"""Prove and persist the domestic Caddy cold-start source without reloading Caddy."""
import argparse
import copy
from contextlib import ExitStack
import fcntl
import hashlib
import json
import os
import re
import stat
import subprocess
import tempfile
import time
import urllib.request
from pathlib import Path

CADDY = 'new-api-seedance-caddy-1'
SOURCE = Path('/opt/new-api/deploy/Caddyfile')
TARGET = '/etc/caddy/Caddyfile'
IMPORT = '/etc/caddy/workbench.snippet'
IMPORT_SOURCE = SOURCE.parent / 'claw-workbench/caddy/Caddyfile.public.snippet'
MAINTENANCE = Path('/opt/new-api/releases/product-sync-20261208/.space-maintenance.lock')
VERSION = b'v2.11.4 h1:XKxkMTgNSizEvKG6QHue6cAsFOteU2qA61w2tKkCWi0='
OPS_HOST = 'ops.nexus-reach.com'
PREFIX = '    handle /api/v1/gateway/distributor-events {'


def docker_exec(*args, payload=None):
    p = subprocess.run(['docker', 'exec', *(['-i'] if payload is not None else []), CADDY, *args],
                       input=payload, stdout=subprocess.PIPE, stderr=subprocess.PIPE, timeout=10)
    if p.returncode:
        # Keep diagnostics restricted: Caddy parse errors can echo matcher text.
        raise RuntimeError(f'Caddy {args[0]} failed ({p.returncode})')
    return p.stdout


def ops_route(state):
    route, = [r for server in state['apps']['http']['servers'].values() for r in server.get('routes', [])
              if r.get('match') == [{'host': [OPS_HOST]}]]
    assert route['handle'][0]['handler'] == 'subroute'
    return route['handle'][0]['routes']


def emitted_value(s):
    assert isinstance(s, str) and re.fullmatch(r'[A-Za-z0-9_:/{.}*+-]+', s), 'unsupported directive string'
    return s


def duration(n):
    assert isinstance(n, int) and n > 0 and n % 1_000_000 == 0
    return f'{n // 1_000_000}ms'


def proxy_lines(v, indent):
    assert set(v) <= {'handler','upstreams','health_checks','load_balancing','headers','transport','stream_close_delay'}
    assert all(set(x) == {'dial'} for x in v['upstreams'])
    bare = 'reverse_proxy ' + ' '.join(emitted_value(x['dial']) for x in v['upstreams'])
    lines = []
    health = v.get('health_checks', {})
    assert set(health) <= {'active','passive'}
    for mode, keys in [('active', {'uri': 'health_uri', 'expect_status': 'health_status', 'fails': 'health_fails',
                                   'passes': 'health_passes', 'interval': 'health_interval', 'timeout': 'health_timeout'}),
                       ('passive', {'fail_duration': 'fail_duration', 'max_fails': 'max_fails'})]:
        for k, x in health.get(mode, {}).items():
            val = duration(x) if k in ('interval','timeout','fail_duration') else emitted_value(x) if k == 'uri' else str(x)
            lines.append(keys[k] + ' ' + val)
    for k, x in v.get('load_balancing', {}).items():
        if k == 'selection_policy':
            assert set(x) == {'weights', 'policy'} and x['policy'] == 'weighted_round_robin'
            assert all(isinstance(w, int) and w > 0 for w in x['weights'])
            lines.append('lb_policy weighted_round_robin ' + ' '.join(map(str, x['weights'])))
        else:
            lines.append({'try_duration': 'lb_try_duration', 'try_interval': 'lb_try_interval'}[k] + ' ' + duration(x))
    if 'stream_close_delay' in v:
        lines.append('stream_close_delay ' + duration(v['stream_close_delay']))
    if 'headers' in v:
        assert v['headers'] == {'response': {'set': {'X-Ops-Release-Slot': ['{http.reverse_proxy.upstream.hostport}']}}}
        lines.append('header_down X-Ops-Release-Slot {http.reverse_proxy.upstream.hostport}')
    if 'transport' in v:
        transport = v['transport']
        assert set(transport) == {'protocol','read_timeout','write_timeout'} and transport['protocol'] == 'http'
        lines += ['transport http {', '    read_timeout ' + duration(transport['read_timeout']),
                  '    write_timeout ' + duration(transport['write_timeout']), '}']
    return [indent + bare] if not lines else [indent + bare + ' {', *(indent + '    ' + line for line in lines), indent + '}']


def reconstruct(source, active, site=OPS_HOST):
    r = ops_route(active)
    assert len(r) == 9 and all(r[i]['group'] == r[4]['group'] for i in (5,6,7))
    group = r[7]['handle'][0]
    assert set(group) == {'handler','routes'} and group['handler'] == 'subroute'
    assert r[4]['match'] == [{'path': ['/api/v1/gateway/distributor-events']}]
    assert r[5]['match'] == [{'method': ['GET'], 'path': ['/api/v1/platform/tenants']}]
    base = source.decode('utf-8')
    start = base.index(PREFIX,base.index(site+' {'))
    end = base.index('    header {', start)
    lines = [PREFIX,*proxy_lines(r[4]['handle'][0]['routes'][0]['handle'][0], '        '),'    }',
             '    @currentTenantList {','        method GET','        path /api/v1/platform/tenants','    }',
             '    handle @currentTenantList {',*proxy_lines(r[5]['handle'][0], '        '),'    }',
             '    handle {','        route {']
    for i, slot in enumerate(group['routes']):
        assert set(slot) <= {'handle', 'match', 'terminal'}
        handlers = slot['handle']; assert handlers[-1]['handler'] == 'reverse_proxy'
        selector = ''
        if 'match' in slot:
            m, = slot['match']
            assert set(m) <= {'path','not'} and 'path' in m
            name = f'@persistedOps{i}'
            paths = ' '.join(map(emitted_value, m['path']))
            if 'not' in m:
                excluded, = m['not']; assert set(excluded) == {'path'}
                lines += ['            '+name+' {', '                path '+paths,
                          '                not path '+' '.join(map(emitted_value,excluded['path'])), '            }']
            else:
                lines.append('            '+name+' path '+paths)
            selector = ' '+name
        if len(handlers) > 1:
            assert selector
            lines.append('            route'+selector+' {')
        for handler in handlers[:-1]:
            assert set(handler) == {'handler','uri'} and handler['handler'] == 'rewrite'
            lines.append('                rewrite * '+emitted_value(handler['uri']))
        if len(handlers) > 1:
            lines.extend(proxy_lines(handlers[-1], '                '))
            lines.append('            }')
        else:
            for line in proxy_lines(handlers[-1], '            '):
                if line.startswith('            reverse_proxy '):
                    line=line.replace('reverse_proxy ', 'reverse_proxy'+selector+' ',1)
                lines.append(line)
    lines.extend(('        }','    }',''))
    return (base[:start]+'\n'.join(lines)+base[end:]).encode()


def rename_generated_groups(state):
    # Preserve global group identity and membership while ignoring Caddyfile counter names.
    ids = {}
    def visit(node):
        if isinstance(node, dict):
            for k in sorted(node):
                v = node[k]
                if k == 'group' and isinstance(v, str) and re.fullmatch(r'group[0-9]+', v) and 'handle' in node:
                    node[k] = ids.setdefault(v, 'canonical-'+str(len(ids)))
                else:
                    visit(v)
        elif isinstance(node, list):
            for v in node:
                visit(v)
    visit(state)


def normalize(state, baseline):
    state = copy.deepcopy(state)
    r = ops_route(state)
    if not baseline:
        # A direct handler and a one-route subroute have the same next/error stack.
        wrapped = r[5]['handle'][0]
        assert set(wrapped) == {'handler','routes'} and wrapped['handler'] == 'subroute'
        one, = wrapped['routes']; assert set(one) == {'handle'} and len(one['handle']) == 1
        r[5]['handle'] = one['handle']
        inner_wrapper, = r[7]['handle'][0]['routes']
        assert set(inner_wrapper) == {'handle'} and len(inner_wrapper['handle']) == 1
        inner = inner_wrapper['handle'][0]
        assert set(inner) == {'handler','routes'} and inner['handler'] == 'subroute'
        r[7]['handle'] = [inner]
        for row in inner['routes']:
            h = row['handle']
            if len(h) != 1 or h[0]['handler'] != 'subroute': continue
            assert set(h[0]) == {'handler','routes'}
            children = h[0]['routes']
            first, second = children
            assert set(first) == {'group','handle'} and first['handle'][0]['handler'] == 'rewrite'
            assert set(second) == {'handle'} and second['handle'][0]['handler'] == 'reverse_proxy'
            count = sum(1 for other in inner['routes'] for nested in other['handle'] for child in nested.get('routes',[]) if child.get('group') == first['group'])
            assert count == 1
            row['handle'] = [y for x in children for y in x['handle']]
    inner = r[7]['handle'][0]['routes']
    for route in inner:
        if route.get('terminal') is True:
            # The native reverse proxy returns a response or error without invoking next
            # (including its handle_response path, which is absent here).
            assert route['handle'][-1]['handler'] == 'reverse_proxy'
            assert 'handle_response' not in route['handle'][-1]
            del route['terminal']
    rename_generated_groups(state)
    return state


def missing(a,b,here='', out=None):
    out = [] if out is None else out
    if type(a) != type(b): out.append((here,'type'))
    elif isinstance(a,dict):
        for k in sorted(a.keys() ^ b.keys()): out.append((here+'/'+k,'presence'))
        for k in sorted(a.keys() & b.keys()): missing(a[k], b[k], here+'/'+k, out)
    elif isinstance(a,list):
        if len(a)!=len(b):out.append((here,'length',len(a),len(b)))
        else:
            for i,(p,q) in enumerate(zip(a,b)):missing(p,q,here+'/'+str(i),out)
    elif a!=b:out.append((here,'value'))
    return out


def sha(b):
    return hashlib.sha256(b).hexdigest()


def config_sha(config):
    return sha(json.dumps(config, sort_keys=True, separators=(',', ':')).encode())


def require(condition, error):
    if not condition:
        raise ValueError(error)


def imports(body):
    # Only literal, standalone imports with a single argument are supported.
    # The in-file snippets are adapted as part of the same source bytes.
    return re.findall(rb'\bimport\s+([^\s#]+)', b'\n'.join(line.split(b'#', 1)[0] for line in body.splitlines()))


def stable_file(path):
    meta = path.lstat()
    require(path.resolve() == path and stat.S_ISREG(meta.st_mode) and meta.st_nlink == 1,
            f'Unexpected source file identity: {path.name}')
    return meta, path.read_bytes()


def startup_state(caddy):
    require(caddy.get('Path') == 'caddy' and caddy.get('Args') == ['run', '--config', TARGET]
            and caddy['State']['Running'] and caddy.get('Name') == '/' + CADDY,
            'Unrecognized Caddy start command or container')
    require(docker_exec('caddy', 'version').strip() == VERSION, 'Caddy version differs from the rehearsed build')
    expected = {TARGET: str(SOURCE), IMPORT: str(IMPORT_SOURCE)}
    actual = {m['Destination']: m['Source'] for m in caddy['Mounts']
              if m['Destination'].startswith('/etc/caddy') and m['Type'] == 'bind' and not m['RW']}
    require(actual == expected and sum(m['Destination'].startswith('/etc/caddy') for m in caddy['Mounts']) == 2,
            'Unrecognized Caddy startup mounts')
    meta, source = stable_file(SOURCE)
    _, snippet = stable_file(IMPORT_SOURCE)
    require(sorted(imports(source)) == sorted([IMPORT.encode(), b'new_api_backend', b'seedance_gateway', b'seedance_gateway'])
            and not imports(snippet) and b'{$' not in source and b'{$' not in snippet,
            'Unrecognized Caddyfile imports or environment interpolation')
    require(docker_exec('cat', IMPORT) == snippet, 'Caddy startup import differs from the running mount')
    return meta, source, snippet, docker_exec('cat', TARGET)


def adapted_source(source):
    return json.loads(docker_exec('caddy', 'adapt', '--config', '/dev/stdin', '--adapter', 'caddyfile', payload=source))


def inspect_caddy():
    return json.loads(subprocess.check_output(['docker', 'inspect', CADDY], timeout=5,
                                              stderr=subprocess.DEVNULL))[0]


def verify_persisted(caddy, active, receipt):
    _, source, snippet, mounted = startup_state(caddy)
    expected = {'caddyId': caddy['Id'], 'startupSha256': sha(source), 'importSha256': sha(snippet)}
    require(receipt.get('ready') is True and all(receipt.get(k) == v for k, v in expected.items()),
            'Caddy recovery receipt no longer matches the startup and live inputs')
    require(mounted == source or sha(mounted) == receipt.get('mountSha256'), 'Caddy running mount changed unexpectedly')
    live = json.loads(active)
    adapted = adapted_source(source)
    require(config_sha(adapted) == receipt.get('startupConfigSha256'), 'Adapted Caddy recovery source changed')
    if sha(active.strip()) == receipt.get('activeSha256'):
        require(normalize(live, True) == normalize(adapted, False),
                'Recovered Caddy startup no longer matches the active ingress')
    else:
        require(live == adapted, 'Live ingress differs from the verified recovered config')
    _, current, current_snippet, current_mount = startup_state(inspect_caddy())
    require((source, snippet, mounted) == (current, current_snippet, current_mount)
            and read_active().strip() == active.strip() and inspect_caddy()['Id'] == caddy['Id'],
            'Caddy inputs changed during recovery verification')


def read_active():
    return docker_exec('wget', '-qO-', 'http://127.0.0.1:2019/config/')


def health():
    for url in ('https://gateway.nexus-reach.com/api/status', 'https://gateway.nexus-reach.com/agency/readyz',
                'https://ops.nexus-reach.com/healthz'):
        with urllib.request.urlopen(url, timeout=3) as result:
            require(result.status == 200, 'Public health check did not pass')


def cpu_counter():
    values = list(map(int, Path('/proc/stat').read_text().splitlines()[0].split()[1:9]))
    return sum(values), values[3] + values[4]


def check_headroom(paths):
    peak = 0
    for path in dict.fromkeys(('/', '/data', '/var/lib/docker', '/var/lib/containerd', '/opt/tokenops/data', *paths)):
        fs = os.statvfs(path)
        used = fs.f_blocks - fs.f_bfree
        reserve = (2 * 1024 ** 2 + fs.f_frsize - 1) // fs.f_frsize
        require(10 * (used + reserve) < 9 * (used + fs.f_bavail), f'90% filesystem threshold: {path}')
    for _ in range(4):
        a, idle = cpu_counter()
        time.sleep(.25)
        b, end_idle = cpu_counter()
        percent = 100 * (1 - (end_idle - idle) / (b - a)) if b > a else 100
        peak = max(percent, peak)
        require(peak < 75, f'CPU {peak:.2f}%: no new maintenance above 75%')
    return round(peak, 2)


def durable_write(path, data, meta=None, existing=None):
    with tempfile.NamedTemporaryFile(dir=path.parent, delete=False) as out:
        tmp = Path(out.name)
        try:
            if meta is not None:
                os.fchown(out.fileno(), meta.st_uid, meta.st_gid)
                os.fchmod(out.fileno(), stat.S_IMODE(meta.st_mode))
            out.write(data)
            out.flush()
            os.fsync(out.fileno())
            if existing is None:
                os.link(tmp, path)
            else:
                current, before = stable_file(path)
                require((current.st_dev, current.st_ino, before) == (meta.st_dev, meta.st_ino, existing),
                        'Caddyfile changed before atomic replacement')
                os.replace(tmp, path)
            directory = os.open(path.parent, os.O_RDONLY | os.O_DIRECTORY)
            try:
                os.fsync(directory)
            finally:
                os.close(directory)
        finally:
            tmp.unlink(missing_ok=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--apply', action='store_true')
    parser.add_argument('--expect-source-sha256')
    parser.add_argument('--expect-active-sha256')
    parser.add_argument('--expect-candidate-sha256')
    parser.add_argument('--evidence-dir', type=Path)
    args = parser.parse_args()
    with ExitStack() as stack:
        for path in (SOURCE.parent / '.gateway-blue-green.lock', SOURCE.parent / '.ops-blue-green.lock', MAINTENANCE):
            lock = stack.enter_context(path.open('rb'))
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        caddy = inspect_caddy()
        meta, source, snippet, mounted = startup_state(caddy)
        raw = read_active()
        live = json.loads(raw)
        candidate = reconstruct(source, live)
        adapted = adapted_source(candidate)
        diff = missing(normalize(live, True), normalize(adapted, False))
        ready = not diff
        now = inspect_caddy()
        meta2, source2, snippet2, mounted2 = startup_state(now)
        require((meta.st_ino, source, snippet, mounted) == (meta2.st_ino, source2, snippet2, mounted2)
                and now['Id'] == caddy['Id'] and read_active() == raw, 'Caddy changed during inspection')
        receipt = {'ready': ready, 'caddyId': caddy['Id'], 'sourceSha256': sha(source), 'activeSha256': sha(raw.strip()),
                   'startupSha256': sha(candidate), 'startupConfigSha256': config_sha(adapted),
                   'mountSha256': sha(mounted), 'importSha256': sha(snippet),
                   'diffPaths': diff[:40], 'startupWritten': False, 'trafficChanged': False}
        if not args.apply:
            print(json.dumps(receipt))
            return 0 if ready else 1
        require(ready and (args.expect_source_sha256, args.expect_active_sha256, args.expect_candidate_sha256)
                == (sha(source), sha(raw.strip()), sha(candidate)), 'Re-run the read-only proof before applying')
        require(len(source) + 2 * len(candidate) < 1024 ** 2, 'Startup files exceed the disk reservation')
        evidence = args.evidence_dir
        require(evidence is not None and evidence.is_absolute() and evidence.resolve() == evidence
                and evidence.parent.is_dir() and not evidence.exists(), 'Use a new, absolute evidence directory')
        health()
        peak = check_headroom((str(SOURCE.parent), str(evidence.parent)))
        require(read_active() == raw and inspect_caddy()['Id'] == caddy['Id'] and stable_file(IMPORT_SOURCE)[1] == snippet,
                'Caddy changed before startup persistence')
        evidence.mkdir(mode=0o700)
        durable_write(evidence / 'Caddyfile.before', source)
        durable_write(evidence / 'Caddyfile.recovered', candidate)
        durable_write(evidence / 'proof.json', json.dumps(receipt).encode())
        try:
            # Atomic rename changes only the source of the next cold start.
            # Do not reload or write through the running mount's older inode.
            durable_write(SOURCE, candidate, meta, existing=source)
            verify_persisted(caddy, raw, receipt)
            health()
            peak = max(peak, check_headroom((str(SOURCE.parent), str(evidence.parent))))
            receipt.update(startupWritten=True, peakCPU=peak)
            durable_write(evidence / 'ready.json', json.dumps(receipt).encode())
        except Exception:
            current, body = stable_file(SOURCE)
            if body == candidate:
                durable_write(SOURCE, source, current, existing=candidate)
            raise
        print(json.dumps(receipt))
        return 0


if __name__ == '__main__':
    if not __debug__:
        raise RuntimeError('Run the recovery tool without Python optimization; shape assertions are required')
    raise SystemExit(main())
