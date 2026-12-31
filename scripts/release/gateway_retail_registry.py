"""Domestic Gateway/Agency retail handoff: prepare, record or recover a locked transition.

The rehearsal group used a private resolver and a disposable, certificate-free
Caddy. Never copy either into production. The supervisor separately proves
quiescence, boot identity, restart policy, five locks, health and rollback.
Only the registry pair can change here; never grant rights or reload an entry.
"""
import hashlib
import json
import os
import stat
import tempfile
import re
from copy import deepcopy
from pathlib import Path

import gateway_joint_canary as canary
import gateway_private_dns as dns
import gateway_primary_stages as stages
import gateway_refund_fleet as fleet
from gateway_refund_fleet import require


SOURCE_WIRE = 'ec69ec76e365d666eb293c9253f33f9fcce32dced7d6ca7e562ffc23a092bad0'
TARGET_WIRE = 'de503eeb412c72edc9884e4da39d4cf2f33ff72f6827b7d98e9a45176a8de12f'
CANDIDATE = 'e42e7e7c7f4ebef959a6f99a8885d78ac39d8bc34b66c143571e9ac11ebebba1'
PROOF = '7296dfe7f9fe6bd5c2db1fdd659a285e5f2299b168742e92d18a04aa22f24244'
RECREATION = '4f57eefd3641c3eeab78117518f25b28e975a72e24449de190c35e93c2239dcc'
HUB_IMAGE = 'sha256:95fc35c6cb75485a864c8413112b6927dd408bb04f24da6e78588102f04421f2'
HUB_WORKER = 'ff2f2575bb4c7e06864e4fbe1f0ef6fd4ef1f7d2d9001c7422a2818f1f2bc728'
PRIMARY = Path('/opt/new-api/releases/cn-joint-9a7d999d1a79-v1/qualification-1798633778872486454')


def encode(value):
    return json.dumps(value, sort_keys=True, separators=(',', ':'), ensure_ascii=False, allow_nan=False).encode()


def _wire(document):
    # The Caddy admin endpoint uses Go's HTML-escaped JSON, unlike the cold file.
    return encode(document).replace(b'&', b'\\u0026').replace(b'<', b'\\u003c').replace(b'>', b'\\u003e')


def _sha(data):
    return hashlib.sha256(data).hexdigest()


def sender_preview(original, proposal, *, revision):
    """Check the two independent Caddy representations, without issuing a marker.

    A sender fleet needs its own live slot, worker and index proofs. Never
    feed the retail fleet's existing enrollment into this proposal.
    """
    destination = {fleet.SENDER: SENDER_WIRE, fleet.REPORT: REPORT_WIRE}.get(revision)
    require(destination and _sha(_wire(original)) == SOURCE_WIRE,
            'incorrect sender origin')
    target = fleet.outbox_entry_proposal(original, revision=revision)
    require(proposal == target and _sha(_wire(proposal)) == destination
            and fleet.outbox_entry_proposal(proposal, reverse=True, revision=revision) == original,
            'incorrect sender destination or rollback')
    return dict(revision=revision, source=SOURCE_WIRE, target=destination, activated=False)


REPORT_WIRE = 'a2fba416452e21b75e40cddcf6b289c5284387dac1afcb1951cd07b7459a20b5'
SENDER_WIRE = '59b67414057217db690700aab46bb5356eb84262ba70d041deb68ffbc0e459e9'


def _slots(marker, record, *, inspect, guard):
    for role in fleet.SLOTS:
        guard()
        node = inspect(marker[role])
        prep = dns.preparation(marker, role)
        require(node['HostConfig']['RestartPolicy']['Name'] == 'unless-stopped' and node['RestartCount'] == 0,
                'slot not durable')
        require(dns.prepared(marker, node, prep) == fleet.target(record, role, node, prep), 'unverified slot')
        if record['slots'][role]['revision'] == fleet.RETAIL:
            canary._retail_receipts(record['slots'][role], prep)


def _rebind(old, old_group, trial, group, *, prepared):
    canary._distinct(old_group, group)
    require(old['caddyConfigSha256'] == SOURCE_WIRE and old_group['corefileSha256'] == canary.CORE
            and old_group['approvedRefundFleet'] == ','.join([fleet.OUTBOX_PAIR[0] + ':' + canary.BINARIES[0]] * 3)
            and group['approvedRefundFleet'] == ','.join([fleet.RETAIL + ':' + canary.RETAIL_BINARY] * 3),
            'wrong generation')
    require(old['revision'] == fleet.OUTBOX_PAIR[0] and old['agencyCommissionAdmissionEnabled'] is False
            and old['commissionAdmissionEnabled'] is False and old['mode'] == trial['mode'] == 'private-dns',
            'wrong routing mode or authority')
    require(group['reserveRoute'] == trial['fallback'] == 'cn-gateway-9a7d999d1-reserve', 'reserve drift')
    out, adopted = deepcopy(old), deepcopy(group)
    for key in ('dnsConfig', 'dnsId', 'corefileSha256', 'caddyId'):
        adopted[key] = old_group[key]
    out['caddyConfigSha256'] = adopted['caddyConfigSha256'] = TARGET_WIRE
    out['refundFleetSha256'] = _sha(encode(adopted))
    out['revision'] = fleet.RETAIL
    out['prepared'] = {}
    for role in fleet.SLOTS:
        p = group['slots'][role]
        require(p['revision'] == fleet.RETAIL and p['binarySha256'] == canary.RETAIL_BINARY
                and p['readyForTraffic'] is True and p['container'] == trial[role]
                and trial[role] == 'cn-gateway-9a7d999d1-' + ('reserve' if role == 'fallback' else role), 'wrong slot')
        candidate = dns.preparation(trial, role)
        require(all(candidate[k] == p[k] for k in ('containerId', 'imageId')), 'wrong preparation')
        row = dict(candidate, revision=fleet.RETAIL, container=trial[role])
        out[role] = trial[role]
        out['prepared'][role] = out['prepared' + role.title()] = row
    require(len({p['imageId'] for p in group['slots'].values()}) == 1, 'mixed images')
    out['imageId'] = out['image'] = group['slots']['blue']['imageId']
    out['binarySha256'] = canary.RETAIL_BINARY
    out['previousPool'] = {key: old[key] for key in ('blue', 'green', 'revision')}
    out['releaseRoot'] = str(PRIMARY.parent)
    out['recreation'] = str(PRIMARY / 'recreation.private.json')
    out['ordinaryScannerOwner'] = 'cn-scan-9a7d999d1-blue'
    out['previousMarkerSha256'] = canary.BASELINE[0]
    out['agencyWorker'] = 'cn-agency-7266dc24c-worker'
    out['agencyWorkerRevision'] = fleet.OUTBOX_PAIR[0]
    out['agencyRevision'] = fleet.RETAIL
    require(len(prepared) == 2 and len({row['containerId'] for row in prepared} | {HUB_WORKER}) == 3,
            'duplicate Hub')
    for name, row in zip(('blue', 'green'), prepared):
        require(set(row) == {'container', 'containerId', 'imageId'} and row['imageId'] == HUB_IMAGE
                and row['container'] == 'cn-agency-9a7d999d1-state-' + name
                and re.fullmatch('[0-9a-f]{64}', row['containerId']), 'wrong Hub binding')
        out['agency' + name.title()] = row['container']
    out['agencyPrepared'] = deepcopy(prepared)
    return out, adopted

def preview(*, original, proposal, prepared, inspect, guard, handles):
    """Return an incomplete, non-installable preview for the release supervisor.

    No write or reload. Discard stale lifecycle pointers: they must be replaced
    with live evidence by the supervisor, never inferred from the old marker.
    """
    def check():
        canary._locks(handles)
        guard()

    check()
    require(_sha(_wire(original)) == SOURCE_WIRE and _sha(encode(original)) == fleet.OUTBOX_BASE
            and _sha(encode(proposal)) == fleet.RETAIL_ENTRY and _sha(_wire(proposal)) == TARGET_WIRE
            and fleet.outbox_entry_proposal(proposal, revision=fleet.RETAIL, reverse=True) == original,
            'unreviewed public entry')
    marker, candidate = canary.MARKER, PRIMARY / canary.MARKER.name
    old = fleet.read_record(marker, canary.BASELINE[0])
    trial = fleet.read_record(candidate, CANDIDATE)
    old_group, group = fleet.load(marker, old), fleet.load(candidate, trial)
    fleet.resolver(old_group, inspect(old['dns']), Path(old['dnsConfig']))
    lease = PRIMARY / 'domestic-primary-stages.json'
    proof = fleet.read_record(lease.with_suffix('.primary-proof.json'), PROOF)
    require(proof['proof']['revision'] == fleet.RETAIL and proof['proof']['writer'] == 5
            and not lease.with_suffix('.returned').exists() and not lease.with_suffix('.returned').is_symlink(),
            'original primary proof unavailable')
    for suffix in ('.started', '.accepted'):
        require(lease.with_suffix(suffix).read_bytes() == proof['grant'].encode(), 'primary never accepted')
    fleet.read_record(lease, proof['grant'])
    recreation = fleet.read_record(PRIMARY / 'recreation.private.json', RECREATION)
    require(set(recreation) == {trial[role] for role in fleet.SLOTS}, 'recreation target drift')
    _slots(old, old_group, inspect=inspect, guard=check)
    _slots(trial, group, inspect=inspect, guard=check)
    out, adopted = _rebind(old, old_group, trial, group, prepared=prepared)
    for node in [*prepared, dict(container=out['agencyWorker'], containerId=HUB_WORKER)]:
        actual = inspect(node['containerId'])
        require(actual['Id'] == node['containerId'] and actual['Name'] == '/' + node['container']
                and actual['State']['Health']['Status'] == 'healthy' and not actual['RestartCount']
                and actual['HostConfig']['RestartPolicy']['Name'] == 'unless-stopped'
                and actual['Config']['Labels']['org.opencontainers.image.revision'] == (
                    fleet.OUTBOX_PAIR[0] if node['containerId'] == HUB_WORKER else fleet.RETAIL), 'Hub not durable')
        if node['containerId'] != HUB_WORKER:
            require(actual['Image'] == HUB_IMAGE and actual['Config']['Image'] == HUB_IMAGE, 'Hub image drift')
            env = actual['Config']['Env']
            for key, value in [('AGENCY_HUB_BACKGROUND_DISABLED', 'true'), ('OPS_DISTRIBUTOR_OUTBOX_D1', 'false'),
                               ('AGENCY_DOMESTIC_COMMISSION_PLAN_ENABLED', 'false'), ('OPS_GATEWAY_ID', 'gateway-production')]:
                require([v for v in env if v.startswith(key + '=')] == [key + '=' + value], 'unexpected Hub duties')
    for key in ('caddyStartupRecoveryReceipt', 'agencyStateReceipt', 'agencyWorkerReceipt', 'lifecycleReceipt',
                'backup', 'primaryHandoff', 'reserveTransition', 'at', 'controller'):
        out.pop(key, None)
    check()
    require(proof['snapshot'] == [_sha((Path(out['dnsConfig']) / k).read_bytes()) for k in ('weights', 'hosts')]
            and fleet.read_record(marker, canary.BASELINE[0]) == old and fleet.load(marker, old) == old_group
            and fleet.load(candidate, trial) == group, 'registration changed')
    # The skeleton intentionally cannot pass the live controller before finalization.
    out.pop('refundFleetSha256')
    return out, adopted


SOURCE_FLEET = '32a6182f5094e955667df1cd912fb824292be979f450804d86c8c68f070e159b'


def _replace_verified(path, data, mode, before_replace):
    with tempfile.NamedTemporaryFile(dir=path.parent, delete=False) as stream:
        temp = Path(stream.name)
        try:
            stream.write(data)
            stream.flush()
            os.fchmod(stream.fileno(), mode)
            os.fsync(stream.fileno())
            require(temp.read_bytes() == data, 'staging write mismatch')
            before_replace()
            os.replace(temp, path)
            stages._sync(path.parent)
        finally:
            temp.unlink(missing_ok=True)


def _pair(paths, directory):
    require(fleet._directory(paths[0].parent) == directory, 'registration directory changed')
    found = []
    for path, mode in zip(paths, (0o644, 0o600)):
        info = path.lstat()
        require(stat.S_ISREG(info.st_mode) and info.st_uid == os.geteuid() and info.st_nlink == 1
                and stat.S_IMODE(info.st_mode) == mode and 0 < info.st_size <= 1 << 20, 'record changed')
        found.append(_sha(path.read_bytes()))
    return tuple(found)


def register_verified(*, original, proposal, prepared, inspect, guard, handles, lifecycle,
                      reviewed, verify_target):
    """Publish only after the independently verified listener transition, still at F5.

    The supervisor seals both target hashes and persists the original bytes BEFORE
    switching. Its verifier must check the live, cold and autosaved configs, DNS,
    lifecycle proofs, durable readers and owner on each call. On uncertain results
    restore ingress first and use recover_registration; never re-run a partial write.
    """
    marker = canary.MARKER
    paths = (marker, marker.with_name(fleet.RECORD))
    directory = fleet._directory(marker.parent)
    draft, group = preview(original=original, proposal=proposal, prepared=prepared,
                           inspect=inspect, guard=guard, handles=handles)
    required = {'at', 'controller', 'caddyStartupRecoveryReceipt', 'agencyStateReceipt',
                'agencyWorkerReceipt', 'lifecycleReceipt', 'backup', 'primaryHandoff', 'reserveTransition'}
    require(type(lifecycle) is dict and set(lifecycle) == required and not required.intersection(draft)
            and all(lifecycle.values()), 'incomplete handoff evidence')
    prior = fleet.read_record(marker, canary.BASELINE[0])
    require(lifecycle['controller'] == prior['controller'] and lifecycle['agencyWorkerReceipt'] ==
            prior['agencyWorkerReceipt'] and all(lifecycle[k] != prior[k] for k in required -
            {'controller', 'agencyWorkerReceipt'}), 'incorrect carried or stale receipts')
    backup = lifecycle['backup']
    require(backup.get('revision') == fleet.RETAIL and backup.get('receipt')
            and all(backup[k] == group['slots']['fallback'][k] for k in ('container', 'containerId', 'imageId')),
            'incorrect fallback receipt')
    new = dict(draft, **lifecycle, refundFleetSha256=_sha(encode(group)))
    data = (encode(new), encode(group))
    expected = tuple(map(_sha, data))
    source = (canary.BASELINE[0], SOURCE_FLEET)
    require(reviewed == expected and len(set(source + expected)) == 4
            and all(0 < len(raw) <= 1 << 20 for raw in data), 'unreviewed registry')
    states = (source, (source[0], expected[1]), expected)

    def check(step):
        guard()
        canary._locks(handles)
        require(_pair(paths, directory) == states[step], 'unexpected registry state')
        require(verify_target(*data) is True, 'target or handoff evidence no longer verified')
        guard()
        require(_pair(paths, directory) == states[step], 'registration changed during verification')
        canary._locks(handles)

    check(0)
    _replace_verified(paths[1], data[1], 0o600, lambda: check(0))
    _replace_verified(paths[0], data[0], 0o644, lambda: check(1))
    check(2)
    require(fleet.load(marker, fleet.read_record(marker, expected[0])) == group, 'registration not confirmed')
    return expected


def recover_registration(original, *, reviewed, handles, guard, verify_original):
    """Recover only the CN registry pair, after the supervisor restored ingress.

    A failed forward install can leave the new fleet beside the old marker.
    Restore the marker first so a repeated recovery encounters the same valid
    intermediate state. Do not derive the approved digests from the live files.
    This cannot roll back the DNS pool, move a grant, or reload any listener.
    """
    marker = canary.MARKER
    paths = (marker, marker.with_name(fleet.RECORD))
    modes = (0o644, 0o600)
    prior = (canary.BASELINE[0], SOURCE_FLEET)
    require(type(original) is tuple and len(original) == 2 and all(type(b) is bytes for b in original)
            and tuple(map(_sha, original)) == prior and json.loads(original[0])['refundFleetSha256'] == prior[1],
            'missing exact pre-release records')
    require(type(reviewed) is tuple and len(reviewed) == 2 and all(type(v) is str and
            re.fullmatch('[a-f0-9]{64}', v) for v in reviewed) and len(set(prior + reviewed)) == 4,
            'missing reviewed installation pair')
    states = (prior, (prior[0], reviewed[1]), reviewed)
    directory = fleet._directory(marker.parent)

    def current():
        guard()
        canary._locks(handles)
        require(verify_original() is True, 'original listener, recovery, or generation five not verified')
        found = _pair(paths, directory)
        require(found in states, 'unrecognized registration state; preserve both fleets')
        canary._locks(handles)
        return states.index(found)

    state = current()
    for index in range(2 - state, 2):
        _replace_verified(paths[index], original[index], modes[index],
                          lambda: require(current() == state, 'registration drift'))
        state -= 1
        require(current() == state, 'registration restore not confirmed')
    require(current() == 0, 'registration not restored')
    return fleet.load(marker, fleet.read_record(marker, prior[0]))
