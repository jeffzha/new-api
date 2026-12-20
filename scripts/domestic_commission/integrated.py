"""One-shot helpers for the guarded domestic release. No daemon or Docker calls."""
from collections.abc import Callable
from contextlib import contextmanager, ExitStack
from dataclasses import dataclass
from datetime import datetime, timezone
import hashlib
import ipaddress
import json
import os
from pathlib import Path
import re
import select
import stat
import subprocess
import tempfile
import time

from ops_route import TENANT

PORT = 18443
GATEWAY = 'gateway-production'
ROUTE = '/run/domestic-commission-routing/current'
BRIDGE_ROLES = ('deliver', 'review', 'project', 'binding-watch')
SELECTED_UNIT = '/etc/systemd/system/domestic-commission-selected.service'
SELECTED_HOLD = SELECTED_UNIT + '.d/91-commission-handoff.conf'


def check_selected_handoff(original, guarded, stopped, *, invocation, pid, hold):
    """Validate three systemctl show observations of one domestic consumer.

    The release lock holder verifies the live executable, unit, source and
    process exit independently. This checks systemd only, not business drain.
    """
    if (not re.fullmatch('[0-9a-f]{32}', invocation) or invocation == '0'*32
            or type(pid) is not int or pid <= 1):
        raise ValueError('reviewed systemd invocation and PID required')
    # Pin the precise guard rather than accepting an arbitrary drop-in that
    # disables automatic restart but still permits an explicit start.
    # A restart queued before reload can skip unit conditions. ExecCondition
    # must independently suppress ExecStart before it can touch any orders.
    if hold != (f'[Unit]\nConditionPathExists=!{SELECTED_HOLD}\n'
                '[Service]\nRestart=no\nExecCondition=/usr/bin/false\n').encode():
        raise ValueError('unexpected selected handoff drop-in')
    common = dict(Id=Path(SELECTED_UNIT).name, FragmentPath=SELECTED_UNIT, LoadState='loaded',
                  UnitFileState='enabled', NeedDaemonReload='no', TriggeredBy='', Job='',
                  ControlPID='0', KillSignal='15', NRestarts='0', InvocationID=invocation,
                  Result='success')
    active = dict(ActiveState='active', SubState='running', MainPID=str(pid))
    inhibited = dict(Restart='no', DropInPaths=SELECTED_HOLD)
    exited = dict(ActiveState='inactive', SubState='dead', MainPID='0', ExecMainStatus='0', ExecMainCode='1')
    for stage, actual, expected in (
            ('original', original, active | dict(Restart='on-failure', DropInPaths='')),
            ('guarded', guarded, active | inhibited), ('stopped', stopped, exited | inhibited)):
        if not (common | expected).items() <= actual.items():
            raise ValueError(f'{stage}: unexpected selected consumer state')
    # systemd retains the original invocation after a clean stop. An empty
    # invocation could instead be a cold boot without the original receipt.
    start = original['StateChangeTimestampMonotonic']
    end = stopped['StateChangeTimestampMonotonic']
    if (not re.fullmatch('[1-9][0-9]*', start) or not re.fullmatch('[1-9][0-9]*', end)
            or guarded['StateChangeTimestampMonotonic'] != start or int(end) <= int(start)):
        raise ValueError('selected consumer run changed or exit is stale')
    return {'systemdExitOnly': True, 'invocation': invocation, 'pid': pid}


def observe_selected_unit():
    """Read one local observation without exporting credentials or unit contents."""
    fields = ('Id,FragmentPath,LoadState,UnitFileState,NeedDaemonReload,TriggeredBy,Job,ControlPID,'
              'KillSignal,NRestarts,InvocationID,Result,ActiveState,SubState,MainPID,Restart,'
              'DropInPaths,ExecMainStatus,ExecMainCode,ConditionResult,StateChangeTimestampMonotonic,'
              'ExecMainStartTimestampMonotonic,ExecMainExitTimestampMonotonic')
    boot = Path('/proc/sys/kernel/random/boot_id').read_text().strip()
    raw = subprocess.check_output(['/usr/bin/systemctl', '--no-pager', 'show', Path(SELECTED_UNIT).name,
                                   '--property=' + fields], timeout=5, text=True,
                                  env={'PATH': '/usr/bin:/bin', 'LANG': 'C'})
    observed = time.monotonic_ns() // 1000
    lines = raw.splitlines()
    row = dict(line.split('=', 1) for line in lines)
    if set(row) != set(fields.split(',')) or len(lines) != len(row):
        raise ValueError('incomplete or ambiguous systemd observation')
    return dict(row, HostBootID=boot, ObservedMonotonic=str(observed))


def check_selected_recovery(original, guarded, stopped, before, restored, confirmed, *,
                            invocation, pid, hold, boot_id):
    """Verify the original service was restored on the same boot after drain.

    The observer stamps every show result with HostBootID. This is a read-only
    consistency check, not permission to remove the hold or start the service.
    """
    if (not re.fullmatch('[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}', boot_id)
            or boot_id.replace('-', '') == '0'*32
            or any(row.get('HostBootID') != boot_id for row in
                   (original, guarded, stopped, before, restored, confirmed))):
        raise ValueError('selected recovery must stay on the reviewed boot')
    for inactive in (stopped, before):
        check_selected_handoff(original, guarded, inactive, invocation=invocation, pid=pid, hold=hold)
    if before['StateChangeTimestampMonotonic'] != stopped['StateChangeTimestampMonotonic']:
        raise ValueError('selected consumer changed while held')

    def timestamp(row, name):
        value = row.get(name)
        if not isinstance(value, str) or not re.fullmatch('[1-9][0-9]*', value):
            raise ValueError('missing selected recovery timestamp')
        return int(value)

    rows = (original, guarded, stopped, before, restored, confirmed)
    times = [timestamp(row, 'ObservedMonotonic') for row in rows]
    if (any(earlier >= later for earlier, later in zip(times, times[1:]))
            or any(timestamp(row, 'StateChangeTimestampMonotonic') > observed
                   for row, observed in zip(rows, times))
            or times[-1] - times[-2] < 4_000_000):
        raise ValueError('missing independent observations across two consumer poll intervals')
    start = timestamp(original, 'ExecMainStartTimestampMonotonic')
    end = timestamp(stopped, 'ExecMainExitTimestampMonotonic')
    if (any(timestamp(row, 'ExecMainStartTimestampMonotonic') != start for row in (guarded, stopped, before))
            or timestamp(before, 'ExecMainExitTimestampMonotonic') != end
            or not start <= int(original['StateChangeTimestampMonotonic'])
            or not times[1] < end <= int(stopped['StateChangeTimestampMonotonic'])):
        raise ValueError('selected exit timestamps do not match the original run')
    new_id, new_pid = restored.get('InvocationID', ''), restored.get('MainPID', '')
    if (not re.fullmatch('[0-9a-f]{32}', new_id) or new_id in (invocation, '0'*32)
            or not re.fullmatch('[1-9][0-9]*', new_pid) or int(new_pid) in (1, pid)):
        raise ValueError('a new selected consumer invocation and PID are required')
    new_start = timestamp(restored, 'ExecMainStartTimestampMonotonic')
    running = timestamp(restored, 'StateChangeTimestampMonotonic')
    if not times[3] < new_start <= running:
        raise ValueError('selected consumer recovery predates the guarded exit')
    # Compare only the reviewed service properties; other show fields (e.g.
    # resource counters) may legitimately change between live observations.
    expected = {key: original[key] for key in (
        'Id', 'FragmentPath', 'LoadState', 'UnitFileState', 'NeedDaemonReload', 'TriggeredBy',
        'Job', 'ControlPID', 'KillSignal', 'NRestarts', 'Result', 'ActiveState', 'SubState',
        'Restart', 'DropInPaths')}
    expected.update(InvocationID=new_id, MainPID=new_pid, ConditionResult='yes',
                    ExecMainStartTimestampMonotonic=str(new_start), ExecMainExitTimestampMonotonic='0',
                    StateChangeTimestampMonotonic=str(running))
    if any(not expected.items() <= row.items() for row in (restored, confirmed)):
        raise ValueError('selected consumer recovery unstable or guard still present')
    return {'systemdRecoveryOnly': True, 'bootId': boot_id, 'previousInvocation': invocation,
            'invocation': new_id, 'pid': int(new_pid)}


@dataclass(frozen=True)
class LegacyHubRun:
    """Reviewed host identities of the domestic Docker --init predecessor."""
    name: str
    container_id: str
    image: str
    started: str
    restarts: int
    init_pid: int
    hub_pid: int
    init_sha256: str
    hub_sha256: str

    def check(self, node, running):
        self._check_policy(node, running, 'no')

    def _check_policy(self, node, running, expected):
        state, host = node['State'], node['HostConfig']
        if (not re.fullmatch(r'cn-agency-[a-z0-9-]+-worker', self.name)
                or not re.fullmatch('sha256:[0-9a-f]{64}', self.image)
                or not re.fullmatch('[0-9a-f]{64}', self.container_id)
                or node['Id'] != self.container_id or node['Name'] != '/' + self.name
                or node['Image'] != self.image or state['StartedAt'] != self.started
                or node['RestartCount'] != self.restarts or host['Init'] is not True
                or host['RestartPolicy']['Name'] != expected or host['AutoRemove'] is not False
                or state['Status'] != ('running' if running else 'exited')
                or state['Running'] is not running or state['Pid'] != (self.init_pid if running else 0)
                or state['ExitCode'] != 0 or state['Error'] != ''
                or any(state[k] is not False for k in ('Paused', 'Restarting', 'Dead', 'OOMKilled'))):
            raise ValueError('legacy Hub identity, restart policy or lifecycle mismatch')
        env = node['Config']['Env']
        for key, value in {'AGENCY_HUB_INSTANCE_ID': self.name, 'OPS_GATEWAY_ID': GATEWAY,
                           'AGENCY_HUB_BACKGROUND_DISABLED': 'false'}.items():
            if [s for s in env if s.startswith(key + '=')] != [key + '=' + value]:
                raise ValueError('legacy domestic Hub role mismatch')
        if any('HANDOFF_DIR' in s.partition('=')[0] for s in env):
            raise ValueError('use the native drain protocol for handoff-aware Hubs')
        if 'ExecIDs' not in node or node['ExecIDs'] not in (None, []):
            raise ValueError('legacy Hub Docker exec state missing or busy')


def _check_private_processes(init, hub):
    # docker exec normally has a parent outside the container, not docker-init.
    # Inspect the container's own procfs from the host, without an exec probe.
    root = Path(f'/proc/{init}/root/proc')
    pids = [p for p in root.iterdir() if p.name.isdecimal()]
    if len(pids) != 2:
        raise ValueError('unexpected legacy Hub namespace processes')
    for pid in (init, hub):
        proc = Path(f'/proc/{pid}')
        ns_pid = next((line.split()[-1] for line in (proc / 'status').read_text().splitlines()
                       if line.startswith('NSpid:')), '')
        local = root / ns_pid
        if ((pid == init) != (ns_pid == '1') or local not in pids
                or not (local / 'ns/pid').samefile(proc / 'ns/pid')
                or not (local / 'exe').samefile(proc / 'exe')):
            raise ValueError('legacy Hub procfs does not match pinned processes')


@dataclass(frozen=True)
class LegacyRestartGuard:
    """Explicit host adapters. No default mutation, start, stop or signal."""
    update_policy: Callable[[str, str], None]
    still_sole_owner: Callable[[LegacyHubRun], bool]


@contextmanager
def observe_legacy_exit(run, inspect_name, *, postgres=None, restart_guard=None):
    """Pin BOTH host processes across an independently controlled exit.

    Under the host release lock, pass a fresh Docker inspect by name. This
    only witnesses physical exit; it cannot authorize a stop or prove drain.
    Call verify.before_exit() after independently draining all bridge callers.
    Pass a fresh legacy_postgres.PostgresExit for the additional DB check.
    An explicit restart_guard can temporarily inhibit Docker restart, never
    job acquisition. It requires exclusive control of all launch/stop sources.
    """
    if restart_guard is not None and (postgres is None or not callable(restart_guard.update_policy)
                                      or not callable(restart_guard.still_sole_owner)):
        raise ValueError('restart guard requires policy, ownership and PostgreSQL adapters')
    initial = 'no' if restart_guard is None else 'unless-stopped'
    run._check_policy(inspect_name(run.name), True, initial)
    init, hub = run.init_pid, run.hub_pid
    if any(type(pid) is not int or pid <= 1 for pid in (init, hub)) or init == hub:
        raise ValueError('two distinct host PIDs required')
    with ExitStack() as stack:
        poller = select.poll()
        fds = set()
        stack.callback(fds.clear)
        for pid, digest in ((init, run.init_sha256), (hub, run.hub_sha256)):
            fd = os.pidfd_open(pid)
            stack.callback(os.close, fd)
            poller.register(fd, select.POLLIN)
            fds.add(fd)
            with open(f'/proc/{pid}/exe', 'rb') as stream:
                if hashlib.file_digest(stream, 'sha256').hexdigest() != digest:
                    raise ValueError('unexpected predecessor executable')

        def check_pair():
            children = [int(n) for path in Path(f'/proc/{init}/task').glob('*/children')
                        for n in path.read_text().split()]
            if (len(fds) != 2 or children != [hub] or not os.path.samefile(f'/proc/{init}/ns/pid', f'/proc/{hub}/ns/pid')
                    or os.path.samefile(f'/proc/{init}/ns/pid', '/proc/self/ns/pid') or poller.poll(0)):
                raise ValueError('expected a live private init/Hub process pair')
            _check_private_processes(init, hub)

        def live_check(policy='no'):
            check_pair()
            live = inspect_name(run.name)
            run._check_policy(live, True, policy)
            if postgres is not None:
                postgres.check_addresses(live)
            check_pair()

        live_check(initial)
        pinned = datetime.now(timezone.utc)
        if not datetime.fromisoformat(run.started) < pinned:
            raise ValueError('invalid predecessor start time')

        checked = None
        released = False
        exit_prepared = False

        if restart_guard is not None:
            def check_owner():
                if restart_guard.still_sole_owner(run) is not True:
                    raise ValueError('legacy Hub sole ownership not confirmed')

            def restore_before_exit():
                if released:
                    return
                # Once a stop may have been issued, a live PID is insufficient
                # to infer cancellation. Never re-arm a possible predecessor.
                if exit_prepared:
                    raise ValueError('legacy exit pending or unverified; review restart policy manually')
                check_owner()
                policy = inspect_name(run.name)['HostConfig']['RestartPolicy']['Name']
                if policy == initial:
                    live_check(initial)  # update failed before it reached Docker
                    return
                live_check()
                restart_guard.update_policy(run.container_id, initial)
                live_check(initial)

            check_owner()
            live_check(initial)
            # Register cleanup before the call: a lost response may still have
            # changed the restart policy. ExitStack keeps both pidfds open.
            stack.callback(restore_before_exit)
            restart_guard.update_policy(run.container_id, 'no')
            live_check()

        def before_exit():
            nonlocal checked, exit_prepared
            checked = None
            live_check()
            if postgres is not None:
                postgres.pin_idle(hub)
                live_check()
            checked = datetime.now(timezone.utc)
            exit_prepared = True

        def verify():
            nonlocal released
            if checked is None:
                raise ValueError('missing final live predecessor check')
            events = poller.poll(0)
            exited = {fd for fd, flags in events if flags & select.POLLIN
                      and not flags & (select.POLLERR | select.POLLNVAL)}
            if len(fds) != 2 or exited != fds:
                raise ValueError('both original processes must have exited')
            node = inspect_name(run.name)
            run.check(node, False)
            finished = node['State']['FinishedAt']
            if not pinned <= checked < datetime.fromisoformat(finished) <= datetime.now(timezone.utc):
                raise ValueError('exit outside observation window')
            proof = {'containerId': run.container_id, 'started': run.started, 'finished': finished,
                     'initPid': init, 'hubPid': hub, 'checked': checked.isoformat(), 'physicalExitOnly': True}
            if postgres is not None:
                proof.update(postgres.check_gone())
                run.check(inspect_name(run.name), False)
            if restart_guard is not None and proof.get('postgresExitObserved') is not True:
                raise ValueError('legacy PostgreSQL exit unconfirmed')
            released = True
            return proof

        verify.before_exit = before_exit
        yield verify


def _read_receipt(path):
    path = Path(path)
    if not path.is_absolute() or path.resolve(strict=True) != path:
        raise ValueError('absolute physical receipt path required')
    with os.fdopen(os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK), 'rb') as stream:
        before = os.fstat(stream.fileno())
        if (not stat.S_ISREG(before.st_mode) or before.st_uid != 0 or before.st_nlink != 1
                or stat.S_IMODE(before.st_mode) != 0o600 or not 0 < before.st_size <= 8192):
            raise ValueError('protected checker receipt required')
        data = stream.read(8193)
        after = path.lstat()
        if (not os.path.samestat(before, after) or before.st_ctime_ns != after.st_ctime_ns
                or before.st_mtime_ns != after.st_mtime_ns or len(data) != before.st_size):
            raise ValueError('receipt changed during verification')
    return (before.st_dev, before.st_ino), json.loads(data)


def _live_bridge_run(container_id, inspect_hub):
    node = inspect_hub(container_id)
    state = node['State']
    if (node['Id'] != container_id or state['Status'] != 'running' or state['Running'] is not True
            or state['Paused'] is not False or state['Restarting'] is not False
            or state.get('Health', {}).get('Status', 'healthy') != 'healthy'
            or type(state['Pid']) is not int or state['Pid'] <= 1):
        raise ValueError('bridge Hub unavailable')
    unit = 'ops-agency-deliver.service'
    fields = 'Id,InvocationID,MainPID,ActiveState,SubState,NeedDaemonReload'
    lines = subprocess.check_output(['/usr/bin/systemctl', '--no-pager', 'show', unit, '--property=' + fields],
                                    timeout=5, text=True, env={'PATH': '/usr/bin:/bin', 'LANG': 'C'}).splitlines()
    row = dict(line.split('=', 1) for line in lines)
    if (len(lines) != len(row) or set(row) != set(fields.split(',')) or row['Id'] != unit
            or row['ActiveState'] != 'active' or row['SubState'] != 'running' or row['NeedDaemonReload'] != 'no'
            or not re.fullmatch('[0-9a-f]{32}', row['InvocationID']) or row['InvocationID'] == '0'*32
            or not re.fullmatch('[1-9][0-9]*', row['MainPID']) or int(row['MainPID']) <= 1):
        raise ValueError('delivery manager unavailable')
    return (state['StartedAt'], state['Pid'],
            dict(service=unit, invocation=row['InvocationID'], pid=int(row['MainPID'])))


def check_bridge_receipts(container_id, bridge_hash, workers, paths, *, started, checked, inspect_hub,
                          original_profile):
    """Compare four independent checker results to an approved candidate.

    The host adapter supplies trusted per-unit results and a UTC observation
    window bounded by the candidate's latest start and the actual reread.
    inspect_hub must return fresh local Docker inspect data for the full ID.
    original_profile is pinned on the serving predecessor before the move,
    independently of the candidate and the four receipt files.
    This is never permission to stop a worker or activate its replacement.
    """
    def digest(value):
        return isinstance(value, str) and re.fullmatch('[0-9a-f]{64}', value)

    if not digest(original_profile):
        raise ValueError('original domestic bridge profile required')
    if (not digest(container_id) or not digest(bridge_hash) or
            set(workers) != set(BRIDGE_ROLES) or set(paths) != set(BRIDGE_ROLES) or
            not all(digest(value) for value in workers.values()) or
            workers['binding-watch'] != workers['deliver']):
        raise ValueError('exact domestic Hub and four reviewed worker hashes required')
    hub_start, hub_pid, manager = _live_bridge_run(container_id, inspect_hub)
    if (started.utcoffset() is None or checked.utcoffset() is None
            or not datetime.fromisoformat(hub_start) <= started < checked <= datetime.now(timezone.utc)):
        raise ValueError('invalid bridge verification window')
    seen_files, seen_times = set(), set()
    for role in BRIDGE_ROLES:
        source, receipt = _read_receipt(paths[role])
        if not source or source in seen_files:
            raise ValueError('distinct receipt files required')
        seen_files.add(source)
        if (receipt.get('handoffRole') != role or receipt.get('hubStartedAt') != hub_start
                or type(receipt.get('hubPid')) is not int or receipt['hubPid'] != hub_pid):
            raise ValueError(f'{role}: wrong role or Hub run')
        # The checker is always read-only. A preview-only target cannot take
        # over the live bridge even if storage-preview and binding succeeded.
        if receipt.get('previewOnly') is not False or receipt.get('bridgeProfileSha256') != original_profile:
            raise ValueError(f'{role}: preview-only or unverified domestic bridge profile')
        if role == 'binding-watch':
            if (receipt.get('deliveryRun') != manager or type(receipt['deliveryRun']['pid']) is not int):
                raise ValueError('running delivery manager not verified')
        elif 'deliveryRun' in receipt:
            raise ValueError('expected a unit preflight, not the live manager check')
        if (receipt.get('bindingReady') is not True or receipt.get('storagePreviewReady') is not True
                or 'error' in receipt or receipt.get('mode') != 'read-only'
                or receipt.get('tenant') != TENANT or receipt.get('gateway') != GATEWAY
                or receipt.get('region') != 'domestic-product' or receipt.get('containerId') != container_id
                or receipt.get('bridgeSha256') != bridge_hash or receipt.get('workerSha256') != workers[role]):
            raise ValueError(f'{role}: bridge receipt mismatch')
        observed_at = datetime.fromisoformat(receipt.get('observedAt') or '')
        if (observed_at.utcoffset() is None or not started < observed_at <= checked or observed_at in seen_times):
            raise ValueError(f'{role}: stale or reused bridge receipt')
        seen_times.add(observed_at)
    if _live_bridge_run(container_id, inspect_hub) != (hub_start, hub_pid, manager):
        raise ValueError('bridge changed while reading receipts')
    return {'bridgeReceiptsChecked': len(seen_files), 'containerId': container_id,
            'bridgeProfileSha256': original_profile}


def gateway_settings(network):
    subnet = ipaddress.IPv4Network(network)
    if subnet.prefixlen < 16 or not any(subnet.subnet_of(ipaddress.IPv4Network(net))
                                       for net in ('10.0.0.0/8', '172.16.0.0/12', '192.168.0.0/16')):
        raise ValueError('reviewed private container network required')
    return {'AGENCY_COMMISSION_SOURCE_NETWORK': str(subnet), 'AGENCY_COMMISSION_SOURCE_PORT': str(PORT),
            'AGENCY_COMMISSION_SOURCE_CERT_FILE': '/run/domestic-commission/source.pem',
            'AGENCY_COMMISSION_SOURCE_KEY_FILE': '/run/domestic-commission/source-key.pem',
            'AGENCY_COMMISSION_SOURCE_CLIENT_CA_FILE': '/run/domestic-commission/ca.pem'}


def ops_settings(tenant):
    if tenant != TENANT:
        raise ValueError('exact domestic product tenant required')
    # No feature switches here: enablement and writer admission are separate.
    return {'OPS_DOMESTIC_COMMISSION_TENANT': tenant,
            'OPS_DOMESTIC_COMMISSION_SOURCE_ROUTE_FILE': ROUTE,
            'OPS_DOMESTIC_COMMISSION_SOURCE_CA_FILE': '/run/domestic-commission/ca.pem',
            'OPS_DOMESTIC_COMMISSION_CERT_FILE': '/run/domestic-commission/ops.pem',
            'OPS_DOMESTIC_COMMISSION_KEY_FILE': '/run/domestic-commission/ops-key.pem'}


def source_record(node, approved_id, network_name, network, generation):
    """Bind an inspected accepted slot, not an alias, host port or HTTP pool."""
    if (not re.fullmatch('[a-f0-9]{64}', approved_id) or node['Id'] != approved_id or
            node['State']['Status'] != 'running' or type(generation) is not int or not 0 < generation < 2**63):
        raise ValueError('accepted running slot and positive generation required')
    values = node['Config']['Env']
    required = dict(gateway_settings(network), OPS_GATEWAY_ID=GATEWAY)
    for key, value in required.items():
        if [s for s in values if s.startswith(key + '=')] != [key + '=' + value]:
            raise ValueError('unexpected gateway listener configuration')
    if any(s.startswith('AGENCY_COMMISSION_SOURCE_LISTEN_ADDRESS=') for s in values):
        raise ValueError('conflicting listener address')
    if (node['HostConfig'].get('NetworkMode') == 'host' or node['HostConfig'].get('PublishAllPorts') or
            (node['NetworkSettings'].get('Ports') or {}).get(f'{PORT}/tcp') or
            (node['HostConfig'].get('PortBindings') or {}).get(f'{PORT}/tcp')):
        raise ValueError('commission source must not be published')
    subnet = ipaddress.IPv4Network(network)
    address = ipaddress.IPv4Address(node['NetworkSettings']['Networks'][network_name]['IPAddress'])
    if address not in subnet or address in (subnet.network_address, subnet.broadcast_address):
        raise ValueError('source is outside reviewed slot network')
    return f'v1 {TENANT} {GATEWAY} {generation} {address}:{PORT}\n'.encode('ascii')


def switch_source(directory, expected, node, approved_id, network_name, network, probe, *, apply=False):
    """Call under the release lock with a fresh source-check callback.

    expected is the exact reviewed previous record (None only on first install).
    The group is inherited from the root-owned routing directory. Rollback is
    another reviewed forward change, never a restore of a stale generation.
    """
    import fcntl
    root = Path(directory)
    info = root.lstat()
    if (not root.is_absolute() or root.resolve() != root or not stat.S_ISDIR(info.st_mode) or
            info.st_uid != 0 or stat.S_IMODE(info.st_mode) != 0o750):
        raise ValueError('protected root-owned routing directory required')
    with os.fdopen(os.open(root / '.switch.lock', os.O_CREAT | os.O_RDWR | os.O_NOFOLLOW, 0o600), 'r+b') as lock:
        fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        path = root / 'current'
        previous = None
        if path.is_symlink() or path.exists():
            state = path.lstat()
            if (not stat.S_ISREG(state.st_mode) or state.st_uid or state.st_gid != info.st_gid or
                    stat.S_IMODE(state.st_mode) != 0o640 or state.st_size > 384):
                raise ValueError('unsafe previous source record')
            previous = path.read_bytes()
        if expected != previous:
            raise ValueError('source route changed; review again')
        generation = 0
        if previous is not None:
            match = re.fullmatch(rf'v1 {TENANT} {GATEWAY} ([1-9][0-9]*) ([0-9.]+):{PORT}\n', previous.decode('ascii'))
            if not match or ipaddress.IPv4Address(match[2]) not in ipaddress.IPv4Network(network):
                raise ValueError('unexpected previous source route')
            generation = int(match[1])
        record = source_record(node, approved_id, network_name, network, generation + 1)
        endpoint = 'https://' + record.decode('ascii').split()[-1]
        if probe(approved_id, endpoint) != {'source_ready': True, 'tenant': TENANT, 'gateway': GATEWAY}:
            raise ValueError('source-check failed')
        if apply:
            tmp = None
            try:
                with tempfile.NamedTemporaryFile(dir=root, prefix='.next-', delete=False) as output:
                    tmp = Path(output.name)
                    os.fchown(output.fileno(), 0, info.st_gid)
                    os.fchmod(output.fileno(), 0o640)
                    output.write(record)
                    output.flush()
                    os.fsync(output.fileno())
                os.replace(tmp, path)
                fd = os.open(root, os.O_RDONLY | os.O_DIRECTORY)
                try:
                    os.fsync(fd)
                finally:
                    os.close(fd)
            finally:
                if tmp is not None:
                    tmp.unlink(missing_ok=True)
        return record
