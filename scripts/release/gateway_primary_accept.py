"""Evidence for the primary-only retention callback. No DNS or authority writes."""
import json
import os
import re
import time

import gateway_primary_recovery as recovery
import gateway_primary_stages as stages


j = stages.j
_require = stages._require


def _model_counts(rows):
    # Per node: successful POSTs, completed streams, incomplete calls,
    # errors, duplicate consumption logs and unverified stream completions.
    _require(set(rows) == {'blue', 'green'}, 'missing model traffic on a primary')
    for counts in rows.values():
        _require(len(counts) == 6 and all(type(n) is int and n >= 0 for n in counts)
                 and counts[0] >= counts[1] > 0 and not any(counts[2:]), 'unverified model completion')


def _receipt_progress(previous, current, selected_ms):
    for cursor, batch, count, received_ms in (previous, current):
        match = re.fullmatch(r'gw-([1-9][0-9]*)-([1-9][0-9]*)', batch)
        _require(match and all(type(n) is int for n in (cursor, count, received_ms)), 'bad receipt')
        lo, hi = map(int, match.groups())
        _require(0 < count <= hi-lo+1 and hi <= cursor, 'receipt outside cursor')
    _require(previous[0] < lo and previous[3] <= selected_ms <= current[3], 'no fresh ordinary receipt')


def _check(proof, grant, now):
    start, end = proof['selectedMs'], proof['observedMs']
    _require(type(start) is type(end) is int and grant['issuedAt']*1000 <= start <= end-22000
             and 0 <= now-end <= 15000 and now-grant['issuedAt']*1000 <= 300000,
             'stale or short observation')
    _require(set(proof) == {'original', 'candidate', 'revision', 'entry', 'writer', 'scanner', 'background',
             'scope', 'tenant', 'oldRecovery', 'newRecovery', 'originalReserveAndHub', 'oldBridgeOwners',
             'scannerFenced', 'noNewFinancialAuthority', 'sameListener', 'streamsIntact', 'externalBoth',
             'privateBoth', 'healthy', 'returnTested', 'model', 'priorReceipt', 'freshReceipt', 'selectedMs',
             'observedMs'}, 'unexpected evidence fields')
    _require(proof['original'] == j.BASELINE[0] and proof['candidate'] == grant['candidateMarker']
             and proof['revision'] == j.fleet.RETAIL and proof['entry'] == j.fleet.OUTBOX_BASE
             and type(proof['writer']) is int and proof['writer'] == 5 and proof['scanner'] == proof['background'] ==
             recovery._name('blue', j.fleet.OUTBOX_PAIR[0]) and proof['scope'] == 'gateway-production'
             and proof['tenant'] == 'tenant_37d7eee224105e97'
             and all(proof[k] is True for k in ('oldRecovery', 'newRecovery', 'originalReserveAndHub',
                 'oldBridgeOwners', 'scannerFenced', 'noNewFinancialAuthority', 'sameListener',
                 'streamsIntact', 'externalBoth', 'privateBoth', 'healthy', 'returnTested')),
             'ownership, route or restart check missing')
    _model_counts(proof['model'])
    _receipt_progress(proof['priorReceipt'], proof['freshReceipt'], start)
    _require(proof['freshReceipt'][3] <= end, 'future receipt')


def accept(path, digest, snapshot, *, handles, observe):
    """Use inside stages.run; observe must independently sample both fleets and DB.

    The evidence is provisional. Only run() may publish .accepted; .returned
    supersedes it. Never interpret a stranded evidence file as an active pool.
    """
    grant, old, root, identity, states = stages._open(path, digest, handles)
    _require(grant['retainPrimary'] and path.with_suffix('.started').read_bytes() == digest.encode()
             and not any(os.path.lexists(path.with_suffix(s)) for s in ('.accepted', '.returned'))
             and snapshot == states[-1] == j._snapshot(root, identity), 'not retaining the final pool')
    new = j._enrolled(path.with_name(j.MARKER.name), grant['candidateMarker'], 2)
    j._distinct(old, new)
    _require([new['slots'][n]['address'] for n in ('blue', 'green')] == grant['candidateAddresses'],
             'wrong candidate addresses')
    proof = observe(old, new)
    _check(proof, grant, time.time_ns()//1_000_000)
    payload = recovery._encode(dict(grant=digest, snapshot=[j._sha(b) for b in snapshot], proof=proof))
    record = path.with_suffix('.primary-proof.json')
    j._locks(handles)
    fd = os.open(record, os.O_CREAT | os.O_EXCL | os.O_WRONLY | os.O_NOFOLLOW, 0o400)
    with os.fdopen(fd, 'wb') as f:
        f.write(payload)
        f.flush()
        os.fsync(f.fileno())
    stages._sync(record.parent)
    saved = j.fleet.read_record(record, j._sha(payload))
    _require(saved == json.loads(payload) and j._snapshot(root, identity) == snapshot
             and j.fleet.read_record(path, digest) == grant, 'persistence readback failed')
    _check(saved['proof'], grant, time.time_ns()//1_000_000)
    j._locks(handles)
    return True
