"""Prepare the domestic pilot's three already-reviewed producers. No Docker writes."""
import hashlib
import os
from pathlib import Path
import re
import stat

from ops_route import TENANT


ROLES = ('blue', 'green', 'standby')
TARGET = '/run/domestic-first-chat'
DIRECTORY = 'AGENCY_DOMESTIC_FIRST_CHAT_DIR'
SCOPE = 'AGENCY_DOMESTIC_COMMISSION_CHAT_SCOPE'
PRODUCERS = 'AGENCY_DOMESTIC_FIRST_CHAT_PRODUCERS'


def _scope(tenant, identity):
    if tenant != TENANT or len(identity) != 3 or any(type(i) is not int or not 0 < i < 2**63 for i in identity):
        raise ValueError('one reviewed domestic agency, customer and token required')
    return ':'.join(map(str, identity))


def _directory(path):
    resolved = Path(path).resolve(strict=True)
    info = resolved.stat()
    if (str(resolved) != str(path) or not re.fullmatch(r'/[A-Za-z0-9_./-]+', str(path))
            or len(os.fsencode(resolved / 'first.sock')) > 107 or not stat.S_ISDIR(info.st_mode)
            or stat.S_IMODE(info.st_mode) != 0o700 or info.st_uid != os.geteuid() or any(resolved.iterdir())):
        raise ValueError('empty private first-chat directory required')
    return info.st_dev, info.st_ino


def _check_base(env):
    if (env.get('OPS_GATEWAY_ID') != 'gateway-production' or env.get('OPS_PUSH_KEY_ID') != 'gateway-production'
            or any(env.get(k, 'false') != 'false' for k in ('AGENCY_DOMESTIC_COMMISSION_PLAN_ENABLED',
                   'AGENCY_DOMESTIC_COMMISSION_PLAN_SETTLEMENT_ENABLED', 'AGENCY_COMPONENT_BILLING_ENABLED'))
            or PRODUCERS in env):
        raise ValueError('unexpected region or money switches on producer')


def prepare(slots, *, tenant, identity, directory):
    """Return only the incremental settings, never copy unrelated credentials."""
    _directory(directory)
    if set(slots) != set(ROLES):
        raise ValueError('all three Gateway roles required')
    result = {}
    for role in ROLES:
        env, binds = slots[role]
        _check_base(env)
        if env.get(SCOPE) or env.get(DIRECTORY):
            raise ValueError('existing pilot must be reconciled first')
        for bind in binds:
            parts = bind.split(':')
            if len(parts) not in (2, 3) or not parts[1].startswith('/'):
                raise ValueError('explicit Linux bind required')
            source, dest = map(Path, parts[:2])
            if '..' in dest.parts or '..' in source.parts:
                raise ValueError('noncanonical mount')
            host = Path(directory)
            if (Path(TARGET).is_relative_to(dest) or dest.is_relative_to(TARGET)
                    or host.is_relative_to(source) or source.is_relative_to(host)):
                raise ValueError('overlapping first-chat mount')
        result[role] = {'environment': {SCOPE: _scope(tenant, identity), DIRECTORY: TARGET},
                        'bind': f'{directory}:{TARGET}:ro'}
    return result


def _producer(node, directory, scope, binary):
    state = node['State']
    if (state['Status'] != 'running' or state['Health']['Status'] != 'healthy' or state['Restarting']
            or state['Paused'] or node['Config']['Entrypoint'] != ['/new-api']):
        raise ValueError('unexpected Gateway lifecycle')
    mounts = [m for m in node['Mounts'] if Path(TARGET).is_relative_to(m['Destination'])
              or Path(m['Destination']).is_relative_to(TARGET) or (m['Type'] == 'bind' and
              (Path(directory).is_relative_to(m['Source']) or Path(m['Source']).is_relative_to(directory)))]
    if (len(mounts) != 1 or mounts[0]['Type'] != 'bind' or mounts[0]['RW'] is not False
            or mounts[0]['Destination'] != TARGET or mounts[0]['Source'] != str(directory)):
        raise ValueError('private read-only first-chat mount required')
    env = {}
    for item in node['Config']['Env']:
        name, sep, value = item.partition('=')
        if not sep or name in env:
            raise ValueError('ambiguous Gateway environment')
        env[name] = value
    _check_base(env)
    if env.get(SCOPE) != scope or env.get(DIRECTORY) != TARGET:
        raise ValueError('unexpected first-chat scope')
    pid = state['Pid']
    if type(pid) is not int or pid <= 1:
        raise ValueError('invalid container PID')
    root = Path('/proc') / str(pid)
    # Docker may omit Init entirely on a direct-entrypoint node. In that
    # case the inspected PID itself must be the reviewed Gateway binary.
    if node['HostConfig'].get('Init') is True:
        children = (root / 'task' / str(pid) / 'children').read_text().split()
        if len(children) != 1:
            raise ValueError('ambiguous Gateway behind init')
        pid = int(children[0])
        root = Path('/proc') / str(pid)
    ticks = (root / 'stat').read_text().rsplit(') ', 1)[1].split()[19]
    uid = next(line.split()[2] for line in (root / 'status').read_text().splitlines() if line.startswith('Uid:'))
    if uid != str(os.geteuid()) or not (root / 'root' / TARGET[1:]).samefile(directory):
        raise ValueError('producer identity or directory changed')
    with (root / 'exe').open('rb') as stream:
        if hashlib.file_digest(stream, 'sha256').hexdigest() != binary:
            raise ValueError('unreviewed producer executable')
    return f'{pid}:{ticks}'


def operator_binding(inspect, pins, *, tenant, identity, directory, guard):
    """Validate twice inside the release lock, return no approval or plan switch."""
    scope = _scope(tenant, identity)
    if (set(pins) != set(ROLES) or len({v[0] for v in pins.values()}) != 3 or
            any(len(v) != 2 or not all(re.fullmatch('[0-9a-f]{64}', s) for s in v) for v in pins.values())):
        raise ValueError('pin three distinct Gateway IDs and their approved binaries')
    mark = _directory(directory)
    peers = []
    for role in ROLES:
        guard()
        cid, binary = pins[role]
        node = inspect(cid)
        if node['Id'] != cid:
            raise ValueError('changed Gateway slot')
        peer = _producer(node, directory, scope, binary)
        peers.append((peer, node['State']['StartedAt'], node['RestartCount'], node['State']['Pid']))
    for role, (peer, start, restarts, init_pid) in zip(ROLES, peers):
        guard()
        cid, _ = pins[role]
        node = inspect(cid)
        pid, ticks = peer.split(':')
        if (node['Id'] != cid or node['State']['StartedAt'] != start or node['RestartCount'] != restarts
                or node['State']['Health']['Status'] != 'healthy' or node['State']['Status'] != 'running'
                or node['State']['Pid'] != init_pid or node['State']['Paused'] or node['State']['Restarting']
                or (Path('/proc') / pid / 'stat').read_text().rsplit(') ', 1)[1].split()[19] != ticks):
            raise ValueError('Gateway restarted during review')
    guard()
    if mark != _directory(directory) or len(set(p[0] for p in peers)) != 3:
        raise ValueError('changed directory or duplicate producer')
    return {DIRECTORY: str(directory), SCOPE: scope, PRODUCERS: ','.join(p[0] for p in peers)}
