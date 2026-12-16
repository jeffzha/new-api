"""One-shot drain for verified domestic *rebuilt* Hubs without handoff locks.

Run inside the host release lock. No Docker restart controls, no activation,
no TERM, no fallbacks and no guessed support based on a tag or an idle queue.
"""
from contextlib import ExitStack
import hashlib
import os
from pathlib import Path
import re
import select
import signal
import stat
import time

from integrated import _check_private_processes


_EVENT = re.compile(r'\[SYS\] [0-9/]+ - [0-9:]+ \| agency worker '
                    r'(drain-only ready|started|drain requested|drained) '
                    r'instance="([a-z0-9-]+)" run=([A-Z2-7]{26}) *')
_ORDER = ['drain-only ready', 'started', 'drain requested', 'drained']
_NO_DRAIN_D8ACE7402 = '24a0eaa384df2bda34c5a20157bd363c6368b2c8228727292f90425bac76564c'


def _phase(logs, name, nonce):
    events = []
    for line in logs.splitlines():
        if not line.startswith('[SYS] ') or ' | agency worker ' not in line:
            continue
        match = _EVENT.fullmatch(line)
        if not match or match[2] != name or match[3] != nonce:
            raise ValueError('unrecognised Hub lifecycle or generation')
        events.append(match[1])
    if len(events) < 2 or events != _ORDER[:len(events)]:
        raise ValueError('missing or ambiguous Hub drain capability')
    return events[-1]


def _reserve(directory, run, nonce):
    """A crash before dispatch also consumes the request. Never auto-retry."""
    if not directory or not Path(directory).is_absolute() or '..' in Path(directory).parts:
        raise ValueError('persistent release journal required')
    flags = os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW
    with ExitStack() as stack:
        base = None
        for part in Path(directory).parts:
            base = os.open(part, flags, dir_fd=base)
            stack.callback(os.close, base)
            info = os.fstat(base)
            if info.st_uid or info.st_mode & 0o022:
                raise ValueError('untrusted journal path')
        if stat.S_IMODE(info.st_mode) != 0o700:
            raise ValueError('private journal directory required')
        name = f'{run.container_id}-{nonce}.intent'
        data = f'v1 {run.started} {run.hub_sha256} {run.init_pid} {run.hub_pid}\n'.encode('ascii')
        fd = os.open(name, os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW, 0o600, dir_fd=base)
        stack.callback(os.close, fd)
        if os.write(fd, data) != len(data):
            raise OSError('incomplete drain intent')
        os.fsync(fd)
        os.fsync(base)


def drain(run, *, approved_binary, nonce, inspect, logs, guard, request=False, journal=None, timeout=150):
    """Default read-only. After dispatch or ambiguity, use only request=False.

    `logs(run)` returns complete untimestamped stdout for only this Docker
    start. `guard(run)` must verify release exclusivity, zero customer traffic,
    bridge and recovery readiness and host headroom, including during polling.
    Use the same durable, root-only host journal for every supervisor. An
    exception after dispatch does not mean the worker is still acquiring.
    """
    if (not re.fullmatch('[a-f0-9]{64}', approved_binary) or approved_binary != run.hub_sha256
            or approved_binary == _NO_DRAIN_D8ACE7402
            or not re.fullmatch('[A-Z2-7]{26}', nonce) or type(request) is not bool
            or type(timeout) is not int or not 1 <= timeout <= 300
            or any(type(pid) is not int or pid <= 1 for pid in (run.init_pid, run.hub_pid))
            or run.hub_pid == run.init_pid):
        raise ValueError('invalid drain-only release pins')
    with ExitStack() as stack:
        poll = select.poll()
        handles = {}
        for pid, expected in ((run.init_pid, run.init_sha256), (run.hub_pid, approved_binary)):
            fd = os.pidfd_open(pid)
            stack.callback(os.close, fd)
            poll.register(fd, select.POLLIN)
            binary = stack.enter_context(Path('/proc', str(pid), 'exe').open('rb'))
            if hashlib.file_digest(binary, 'sha256').hexdigest() != expected:
                raise ValueError('unverified Hub process')
            handles[pid] = (fd, binary)

        def pin():
            if guard(run) is not True:
                raise ValueError('Hub release guard refused')
            run.check(inspect(run.name), True)
            _check_private_processes(run.init_pid, run.hub_pid)
            proc = Path('/proc', str(run.hub_pid))
            children = [int(n) for path in Path('/proc', str(run.init_pid), 'task').glob('*/children')
                        for n in path.read_text().split()]
            if (children != [run.hub_pid] or any(not os.path.samefile(f'/proc/{pid}/exe', binary.fileno())
                    for pid, (_, binary) in handles.items()) or (proc/'ns/pid').samefile('/proc/self/ns/pid') or
                    not (proc/'ns/pid').samefile(f'/proc/{run.init_pid}/ns/pid') or poll.poll(0)):
                raise ValueError('Hub generation no longer pinned')

        def observe():
            pin()
            phase = _phase(logs(run), run.name, nonce)
            pin()
            return phase

        phase = observe()
        if request:
            if phase != 'started':
                raise ValueError('already draining or drained; never retry')
            _reserve(journal, run, nonce)
            if observe() != phase:
                raise ValueError('Hub lifecycle changed before dispatch')
            signal.pidfd_send_signal(handles[run.hub_pid][0], signal.SIGUSR1)
            end = time.monotonic() + timeout
            while True:
                current = observe()
                if _ORDER.index(current) < _ORDER.index(phase):
                    raise ValueError('Hub lifecycle regressed')
                phase = current
                if phase == 'drained':
                    break
                if time.monotonic() >= end:
                    raise TimeoutError('drain not confirmed; inspect the same run, do not retry')
                time.sleep(.5)
        return dict(container=run.container_id, started=run.started, run=nonce, phase=phase,
                    loopsDrained=phase == 'drained', successorAuthorized=False)
