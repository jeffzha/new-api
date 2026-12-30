"""Supervised staged migration of the domestic primary DNS pool only.

The six application slots stay online. The shared listener, the four reserve
routes, Hub, jobs, and writer remain separately owned. A durable primary pool
requires a second, independently approved handoff receipt. No implicit grant.
"""
import ipaddress
import os
from pathlib import Path
import re
import time

import gateway_joint_canary as j


SHARES = (0, 0, 5, 25, 50, 100, 100)
SCOPE = 'cn-retail-primary-stages-v1'


def _require(ok, message):
    if not ok:
        raise ValueError('Domestic staged DNS: ' + message)


def _states(original, old, new):
    addresses = [*old, *new]
    _require(isinstance(new, list) and len(old) == len(new) == 2 and len(set(addresses)) == 4, 'overlapping primary pools')
    for value in addresses:
        addr = ipaddress.IPv4Address(value)
        _require(str(addr) == value and addr.is_private and not addr.is_loopback
                 and not addr.is_unspecified and not addr.is_link_local, 'unsafe address')
    weights, hosts = original

    def members(pool, alternate):
        return j.dns.replace_gateway_hosts(hosts.decode(), pool, alternate).encode()

    def weighted(pool, values):
        return ('new-api\n' + ''.join(f'{ip} {v}\n' for ip, v in zip(pool, values))).encode()

    _require(weights == weighted(old, (50, 50)) and hosts == members(old, old[1])
             and not set(new).intersection(hosts.decode().split()), 'unexpected original pool')
    both = members(addresses, old[1])
    target = members(new, new[1])
    # Load weights first. Never publish a zero weight (CoreDNS can fall back to
    # a uniform pool). Withdraw the old addresses before trimming the file.
    start = weighted(addresses, (95, 95, 5, 5))
    equal = weighted(addresses, (50, 50, 50, 50))
    return (original, (start, hosts), (start, both),
            (weighted(addresses, (75, 75, 25, 25)), both), (equal, both),
            (equal, target), (weighted(new, (50, 50)), target))


def _sync(directory):
    fd = os.open(directory, os.O_DIRECTORY)
    try:
        os.fsync(fd)
    finally:
        os.close(fd)


def _move(root, identity, states, src, dst):
    _require(abs(src - dst) == 1 and j._snapshot(root, identity) == states[src], 'unknown state')
    field, = [n for n in range(2) if states[src][n] != states[dst][n]]
    j.dns.atomic(root / ('weights', 'hosts')[field], states[dst][field].decode())
    _sync(root)
    _require(j._snapshot(root, identity) == states[dst], 'unconfirmed write')


def _return(root, identity, states, verify, resolve):
    # Crash recovery uses the actual pair of files, not a possibly lost receipt.
    # Never pass back through an increased candidate share. Remove both new
    # addresses first, even when their application, DNS or entry has failed.
    verify()
    current = j._snapshot(root, identity)
    known = set(states)
    for wt, _ in states[1:-1]:
        known.add((wt, states[0][1]))
    _require(current in known, 'foreign resolver state; keep both fleets')
    # At 100% the trimmed weights do not include the old pool. Preload both
    # while only the new pool is visible, then withdraw it in a single rename.
    if current == states[-1]:
        _move(root, identity, states, len(states)-1, len(states)-2)
        current = states[-2]
    if current == states[-2]:
        _require(resolve('undo-prepare', current) is True, 'return weights uncertain')
    clean = (current[0], states[0][1])
    if current != clean:
        verify()
        _move(root, identity, (current, clean), 0, 1)
    _require(resolve('undo-hosts', clean) is True, 'old addresses uncertain')
    if clean != states[0]:
        verify()
        _move(root, identity, (clean, states[0]), 0, 1)
    verify()
    _require(resolve('restored', states[0]) is True and j._snapshot(root, identity) == states[0],
             'return not verified')


def _advance(root, identity, states, verify, resolve, observe, rollback, finalize):
    _require(j._snapshot(root, identity) == states[0] and resolve('before', states[0]) is True,
             'baseline not serving')
    keep = False
    try:
        for step in range(1, len(states)):
            verify(step)
            _move(root, identity, states, step - 1, step)
            _require(resolve(step, states[step]) is True, 'resolution not confirmed')
            _require(observe(step, SHARES[step]) is True, 'missing public evidence')
        verify(len(states)-1)
        _require(j._snapshot(root, identity) == states[-1], 'final state drift')
        if finalize is not None:
            _require(finalize(states[-1]) is True, 'persistent acceptance missing')
            keep = True
    finally:
        if not keep:
            _return(root, identity, states, rollback, resolve)
    return keep


def _open(path, digest, handles):
    j._locks(handles)
    j._directory(path.parent)
    grant = j.fleet.read_record(path, digest)
    _require(path.name == 'domestic-primary-stages.json' and path.parent != j.MARKER.parent
             and grant['scope'] == SCOPE and grant['baseline'] == list(j.BASELINE)
             and grant['site'] == 'gateway-production' and grant['writerGeneration'] == 5
             and grant['candidateRevision'] == j.fleet.RETAIL
             and grant['entry'] == j.fleet.OUTBOX_BASE and grant['shares'] == list(SHARES)
             and all(grant[k] is False for k in ('backgroundTransfer', 'd1', 'recovery', 'reload'))
             and all(re.fullmatch('[0-9a-f]{64}', grant[k]) for k in ('candidateMarker', 'review'))
             and type(grant['issuedAt']) is int and type(grant['retainPrimary']) is bool,
             'wrong release scope')
    old = j._enrolled(j.MARKER, j.BASELINE[0], 0)
    root = Path(old['dnsConfig'])
    before = tuple(grant[k].encode() for k in ('weights', 'hosts'))
    _require([j._sha(x) for x in before] == list(j.BASELINE[1:]), 'wrong original DNS')
    pair = [old['slots'][k]['address'] for k in ('blue', 'green')]
    states = _states(before, pair, grant['candidateAddresses'])
    return grant, old, root, j._directory(root), states


def _receipt(path, digest, suffix):
    with path.with_suffix(suffix).open('xb') as f:
        f.write(digest.encode())
        f.flush()
        os.fsync(f.fileno())
    _sync(path.parent)


def recover(path, digest, *, handles, resolve, rollback_ready):
    """Only the original generation and owners may undo a recorded pool change."""
    grant, old, root, identity, states = _open(path, digest, handles)
    _require(path.with_suffix('.started').read_bytes() == digest.encode()
             and not path.with_suffix('.returned').exists(), 'not an open release')

    def verify():
        j._locks(handles)
        _require(j._enrolled(j.MARKER, j.BASELINE[0], 0) == old and rollback_ready(old, grant) is True,
                 'previous release not safe')
        j._locks(handles)

    _return(root, identity, states, verify, resolve)
    _receipt(path, digest, '.returned')


def run(path, digest, *, handles, guard, resolve, observe, rollback_ready, accept=None):
    """Call under exclusive supervision. None of the callbacks may switch owners.

    guard must check independent, current production evidence and the monitor.
    resolve must prove both DNS paths, the alternate and the actual files.
    observe must verify external selection, in-flight calls and business health.
    accept must persist and re-read a primary-only receipt for the exact state;
    it does not promote the passive entry or release any old slot.
    """
    grant, old, root, identity, states = _open(path, digest, handles)
    candidate = path.with_name(j.MARKER.name)
    _require((accept is None or callable(accept)) and (accept is not None) == grant['retainPrimary'] and not path.with_suffix('.returned').exists()
             and not path.with_suffix('.accepted').exists(), 'unexpected retention authority')
    started = time.monotonic()

    def verify_old():
        j._locks(handles)
        _require(j._enrolled(j.MARKER, j.BASELINE[0], 0) == old and rollback_ready(old, grant) is True,
                 'old pool or owner drift')
        j._locks(handles)

    def forward(step):
        verify_old()
        new = j._enrolled(candidate, grant['candidateMarker'], 2)
        j._distinct(old, new)
        _require([new['slots'][k]['address'] for k in ('blue', 'green')] == grant['candidateAddresses']
                 and guard(step, old, new, grant) is True and j.fleet.read_record(path, digest) == grant
                 and 0 <= time.time() - grant['issuedAt'] <= 300 and time.monotonic() - started <= 300,
                 'expired, unverified or changed release')
        j._locks(handles)

    def keep(snapshot):
        _require(accept(digest, snapshot) is True, 'retained route not independently sealed')
        forward(len(states)-1)
        _require(j._snapshot(root, identity) == snapshot, 'retained route drift')
        _receipt(path, digest, '.accepted')
        return True

    _require(0 <= time.time() - grant['issuedAt'] <= 60, 'stale grant')
    _receipt(path, digest, '.started')
    retained = _advance(root, identity, states, forward, resolve, observe, verify_old,
                        keep if accept is not None else None)
    if not retained:
        _receipt(path, digest, '.returned')
    return retained
