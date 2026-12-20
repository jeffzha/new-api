"""One-shot repair for the domestic legacy resolver bind, never a polling job."""
import ipaddress
import os
from pathlib import Path
import stat


def require(ok, stage):
    if not ok:
        raise RuntimeError(stage)


def body(address):
    ip = ipaddress.IPv4Address(address)
    require(ip in ipaddress.IPv4Network('172.19.0.0/16'), 'unexpected-network')
    return (f'nameserver {ip}\nnameserver 127.0.0.11\nsearch .\n'
            'options edns0 trust-ad ndots:0 timeout:1 attempts:1\n').encode()


def inspect_bind(proc, fd, identity):
    node = os.fstat(fd)
    path = proc/'root/etc/resolv.conf'
    require(stat.S_ISREG(node.st_mode) and stat.S_IMODE(node.st_mode) == 0o600
            and node.st_uid == 0 and node.st_nlink == 0
            and (node.st_dev, node.st_ino) == identity
            and os.path.samestat(path.lstat(), node), 'unexpected-inode')
    rows = [line.split() for line in (proc/'mountinfo').read_text().splitlines()
            if line.split()[4] == '/etc/resolv.conf']
    dev = f'{os.major(node.st_dev)}:{os.minor(node.st_dev)}'
    # VFS exposes the path under the container layer; overlay shows it from '/'.
    require(len(rows) == 2 and rows[1][1] == rows[0][0] and rows[1][2] == dev
            and rows[1][3].endswith('/tmp/gateway-resolv.private//deleted')
            and rows[1][5].startswith('rw,'), 'unexpected-mount')


def repair(*, pid, identity, previous, target, before, observe, restored):
    """Caller holds release locks and supplies fresh control, monitoring and rollback checks."""
    require(type(pid) is int and pid > 1 and all(map(callable, [before, observe, restored])), 'inputs')
    old, new = body(previous), body(target)
    start = old.index(b'\n') - 2
    require(old != new and old[start-1:start] == b'.' and old[:start] == new[:start]
            and old[start+2:] == new[start+2:] and new[start:start+2].isdigit()
            and old[start:start+2].isdigit(), 'not-equal-width')
    proc = Path('/proc')/str(pid)
    fd = os.open(proc/'root/etc/resolv.conf', os.O_RDWR | os.O_NOFOLLOW | os.O_CLOEXEC)
    try:
        def read():
            return os.pread(fd, len(old)+1, 0)

        def publish(value):
            require(os.pwrite(fd, value[start:start+2], start) == 2, 'short-write')
            os.fsync(fd)
            require(read() == value, 'read-back')

        inspect_bind(proc, fd, identity)
        require(read() == old and before() is True, 'preflight')
        inspect_bind(proc, fd, identity)
        require(read() == old, 'changed-before-repair')
        try:
            publish(new)
            require(observe() is True, 'observation')
            inspect_bind(proc, fd, identity)
            require(read() == new, 'changed-during-observation')
        except BaseException:
            # Restore only our two bytes on the already pinned descriptor. Never
            # reopen a path after a container restart or overwrite another edit.
            current = read()
            require(current in (old, new, old[:start]+new[start:start+1]+old[start+1:]), 'rollback-conflict')
            if current != old:
                publish(old)
            require(restored() is True, 'rollback-not-verified')
            raise
    finally:
        os.close(fd)
