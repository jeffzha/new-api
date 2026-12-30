"""Stage only previously absent, content-addressed commission Gateway assets.

The domestic release supervisor supplies a sealed manifest, its independent
pin, a fresh release guard, and a GET-only verifier for the existing public
archive. Never replace an image manifest, load Caddy or change traffic here.
"""
import hashlib
import json
import os
from pathlib import Path
import re
import stat
import tempfile


def _check(ok, reason):
    if not ok:
        raise ValueError(reason)


def _sha(data):
    return hashlib.sha256(data).hexdigest()


def _directory(path):
    node = path.lstat()
    _check(path.resolve(strict=True) == path and stat.S_ISDIR(node.st_mode)
           and node.st_uid == os.geteuid() and not node.st_mode & 0o022, 'untrusted archive')
    return node.st_dev, node.st_ino


def _check_file(path, expected):
    node = path.lstat()
    _check(stat.S_ISREG(node.st_mode) and not node.st_mode & 0o022 and node.st_size < 16 << 20
           and _sha(path.read_bytes()) == expected, 'asset conflict')


def stage(root, manifest, *, pin, additions, guard, verify):
    """Hold release locks through this call. A partial result is not readiness.

    Files already published are immutable: don't unlink a sibling release's
    files on rejection, or break a browser that has already fetched an entry.
    """
    return _stage(root, manifest, pin, additions, guard, verify, retail=False)


def stage_retail(root, manifest, *, additions, guard, verify):
    """Only the independently reviewed retail set, including paired notices.

    Check the entire inventory again on resume. No new manifest, generic path
    allowance or arbitrary list of additions is accepted by this entry point.
    """
    pin = 'd486d4f7ec9cae412a0bf55e18f4c455903e0b2594822f1edd6ef76007a1d872'
    expected = '99286e1ebb562e03838f3fd5cc9156724d3a9c13edc873cb7fd7027dbd2fe045'
    additions = dict(additions)
    _check(_sha(json.dumps(sorted(additions), separators=(',', ':')).encode()) == expected,
           'unreviewed inventory')
    _check(_sha(json.dumps(manifest, separators=(',', ':'), sort_keys=True).encode()) == pin,
           'unreviewed retail package')
    missing = {}
    for name, body in additions.items():
        _check(re.fullmatch(r'/static/(js/(async/)?[A-Za-z0-9_-]+\.[a-f0-9]{10}\.js(\.LICENSE\.txt)?|'
                            r'css/(async/)?[A-Za-z0-9_-]+\.[a-f0-9]{10}\.css)', name)
               and (not name.endswith('.LICENSE.txt') or name[:-12] in manifest['files'])
               and isinstance(body, bytes) and 0 < len(body) < 16 << 20
               and _sha(body) == manifest['files'][name], 'unapproved retail asset')
        if not os.path.lexists(Path(root) / name[1:]):
            missing[name] = body
    return _stage(root, manifest, pin, missing, guard, verify, retail=True)


def _stage(root, manifest, pin, additions, guard, verify, *, retail):
    root = Path(root)
    identity = _directory(root)
    raw = json.dumps(manifest, separators=(',', ':'), sort_keys=True).encode()
    _check(_sha(raw) == pin, 'wrong release manifest')
    doc = json.loads(raw)
    files = doc['files']
    _check(re.fullmatch('[0-9a-f]{40}', doc['release']) and files and doc['entries']
           and set(doc['entries']) <= files.keys() and set(additions) <= files.keys()
           and (0 <= len(additions) <= 52 if retail else 0 < len(additions) <= 16), 'wrong scope')
    additions = dict(additions)
    paths = {}
    for i, (name, expected) in enumerate(files.items()):
        if i % 32 == 0:
            _check(guard() is True, 'guard stopped')
        _check(re.fullmatch('/static/[A-Za-z0-9._/-]+', name) and re.fullmatch('[a-f0-9]{64}', expected)
               and not set(name[1:].split('/')) & {'', '.', '..'}, 'unsafe path')
        path = root / name[1:]
        paths[name] = path, _directory(path.parent)
        if name in additions:
            _check((retail or re.fullmatch(r'/static/(js/(async/)?[A-Za-z0-9_-]+\.[a-f0-9]{8,64}\.js|'
                                r'css/[A-Za-z0-9_-]+\.[a-f0-9]{8,64}\.css)', name))
                   and isinstance(additions[name], bytes) and not os.path.lexists(path) and 0 < len(additions[name]) < 16 << 20
                   and _sha(additions[name]) == expected, 'not an approved missing chunk')
        else:
            _check_file(path, expected)
    # Same filesystem, outside the public /static tree. Publish dependencies first.
    for name in sorted(additions, key=lambda n: n in doc['entries']):
        path, parent = paths[name]
        with tempfile.TemporaryDirectory(dir=root) as td:
            src = Path(td) / 'part'
            with src.open('xb') as stream:
                stream.write(additions[name])
                stream.flush()
                os.fchmod(stream.fileno(), 0o644)
                os.fsync(stream.fileno())
            _check_file(src, files[name])
            _check(guard() is True and _directory(root) == identity and _directory(path.parent) == parent,
                   'changed before publish')
            os.link(src, path, follow_symlinks=False)
            fd = os.open(path.parent, os.O_DIRECTORY | os.O_NOFOLLOW)
            try:
                os.fsync(fd)
            finally:
                os.close(fd)
    for i, (name, expected) in enumerate(files.items()):
        if i % 16 == 0:
            _check(guard() is True, 'guard stopped')
        path, parent = paths[name]
        _check(_directory(path.parent) == parent, 'archive directory changed')
        _check_file(path, expected)
        _check(verify(name, expected) is True, 'public response differs')
    _check(guard() is True and _directory(root) == identity, 'release changed')
    return dict(revision=doc['release'], manifest=pin, staged=sorted(additions),
                verified=len(files), trafficChanged=False)


def _runtime(node, slot, root):
    """Check both the immutable bind and the actual process behind Docker init."""
    state = node['State']
    _check(node['Id'] == slot['containerId'] and node['Image'] == slot['imageId']
           and node['Config']['Labels']['org.opencontainers.image.revision'] == slot['revision']
           and node['Config']['Entrypoint'] == ['/new-api'] and state['Status'] == 'running'
           and not state['Paused'] and not state['Restarting'] and node['RestartCount'] == 0
           and state.get('Health', {}).get('Status') == 'healthy', 'unverified slot')
    mount, = [m for m in node['Mounts'] if m['Destination'] == '/new-api']
    _check(mount['Type'] == 'bind' and mount['RW'] is False
           and mount['Source'] == str(root / 'new-api'), 'unexpected runtime mount')
    pid = state['Pid']
    _check(type(pid) is int and pid > 1, 'invalid init pid')
    if node['HostConfig'].get('Init') is True:
        child, = Path('/proc', str(pid), 'task', str(pid), 'children').read_text().split()
        pid = int(child)
    process = Path('/proc', str(pid))
    ticks = (process / 'stat').read_text().rsplit(') ', 1)[1].split()[19]
    file = root / 'new-api'
    info = file.lstat()
    _check(stat.S_ISREG(info.st_mode) and info.st_uid == os.geteuid() and not info.st_mode & 0o222
           and info.st_mode & 0o100 and info.st_nlink == 1 and (process / 'exe').samefile(file)
           and (process / 'root/new-api').samefile(file), 'unverified executable')
    with file.open('rb') as src:
        _check(hashlib.file_digest(src, 'sha256').hexdigest() == slot['binarySha256'], 'binary mismatch')
    return state['StartedAt'], state['Pid'], pid, ticks, info.st_dev, info.st_ino, info.st_ctime_ns


def verify_bound(root, manifest, slot, *, inspect, landing, direct, public, guard):
    """Return a per-container receipt. Never replace the shared base image record."""
    root = Path(root)
    identity = _directory(root)
    raw = json.dumps(manifest, separators=(',', ':'), sort_keys=True).encode()
    doc = json.loads(raw)
    pin = dict(slot)
    _check(set(pin) == {'containerId', 'imageId', 'revision', 'binarySha256', 'manifest'}
           and all(re.fullmatch('[a-f0-9]{64}', pin[k]) for k in ('containerId', 'binarySha256', 'manifest'))
           and re.fullmatch('sha256:[a-f0-9]{64}', pin['imageId'])
           and re.fullmatch('[a-f0-9]{40}', pin['revision']) and doc['release'] == pin['revision']
           and _sha(raw) == pin['manifest'], 'unapproved release')
    files = doc['files']
    refs = doc['entries']
    _check(refs and sorted(set(refs)) == refs and set(refs) <= files.keys()
           and all(re.fullmatch('/static/[A-Za-z0-9._/-]+', path)
                   and not set(path[1:].split('/')) & {'', '.', '..'}
                   and re.fullmatch('[a-f0-9]{64}', value) for path, value in files.items()), 'invalid manifest')

    def snapshot():
        _check(guard() is True and identity == _directory(root), 'release changed')
        node = inspect(pin['containerId'])
        stamp = _runtime(node, pin, root)
        _check(landing(node) == refs, 'HTML does not match bundle')
        return node, stamp

    node, before = snapshot()
    for path in refs:
        _check(guard() is True and direct(node, path, files[path]) is True, 'entry differs')
    for path, expected in files.items():
        _check(guard() is True and public(path, expected) is True, 'archive differs')
    _check(snapshot()[1] == before and guard() is True, 'process changed')
    return dict(pin, ready=True, files=len(files), entries=len(refs), startedAt=before[0],
                processStartTicks=before[3], processId=before[2], scope='domestic-static-assets-only')
