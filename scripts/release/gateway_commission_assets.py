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
    root = Path(root)
    identity = _directory(root)
    raw = json.dumps(manifest, separators=(',', ':'), sort_keys=True).encode()
    _check(_sha(raw) == pin, 'wrong release manifest')
    doc = json.loads(raw)
    files = doc['files']
    _check(re.fullmatch('[0-9a-f]{40}', doc['release']) and files and doc['entries']
           and set(doc['entries']) <= files.keys() and set(additions) <= files.keys()
           and 0 < len(additions) <= 16, 'wrong scope')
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
            _check(re.fullmatch(r'/static/(js/(async/)?[A-Za-z0-9_-]+\.[a-f0-9]{8,64}\.js|'
                                r'css/[A-Za-z0-9_-]+\.[a-f0-9]{8,64}\.css)', name)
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
