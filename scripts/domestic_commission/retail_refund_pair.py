"""Exact CN retail refund producer evidence. Offline only; never issues recovery or routes traffic."""
import hashlib
import json
from pathlib import Path
import subprocess

import tier_recovery as prior


REVISION = '9a7d999d1a792ead371c2dc8a14746d39d32ff67'
REVIEW = 'e3e3923aea0d65ced32ddfb402dd501769014b58eb0921ab34dac0a353313417'
SENDER_REVISION = '74e411d7dd9829412d572d08bd45ee7ed4b31b6c'
SENDER_REVIEW = 'e0c31a612b71b137572f10a3c909e671231a1cd0f7341cc3164d45d51abae39b'
SCOPE = 'tenant_37d7eee224105e97/gateway-production'


def _file_digest(path):
    if not path or Path(path).is_symlink() or not Path(path).is_file():
        raise ValueError('missing or indirect release artifact')
    with Path(path).open('rb') as src:
        return hashlib.file_digest(src, 'sha256').hexdigest()


def refund_fleet_ldflag(repo, slots, *, scope, review, hub, bridge, indexes, manifest):
    """Require a full retail trio. Use the original tier_recovery API for the old trio."""
    return _verified_flags(repo, slots, REVISION, REVIEW, scope, review, hub, bridge, indexes, manifest)


def sender_refund_fleet_ldflag(repo, slots, *, scope, review, hub, bridge, indexes, manifest):
    """Offline sender build only. Never substitute it for an existing retail deployment."""
    return _verified_flags(repo, slots, SENDER_REVISION, SENDER_REVIEW, scope, review, hub, bridge, indexes, manifest)


def _verified_flags(repo, slots, revision, review_pin, scope, review, hub, bridge, indexes, manifest):
    if set(slots) != set(prior.ROLES) or scope != SCOPE or not review:
        raise ValueError('one complete domestic retail trio required')
    raw = Path(review).read_bytes()
    if hashlib.sha256(raw).hexdigest() != review_pin:
        raise ValueError('wrong retail review')
    record = json.loads(raw)
    site = record['site']
    trio = record['artifacts']
    tree = subprocess.check_output(['git', '--no-replace-objects', 'rev-parse', revision + '^{tree}'],
                                   cwd=repo).decode('ascii').strip()
    if (record['schema'] != 'domestic-retail-refund-compat-v1' or record['commit'] != revision
            or record['base'] != prior.PRICING or record['fixAncestor'] != prior.FIX or record['tree'] != tree
            or site['tenant'] + '/' + site['gateway'] != scope or record['previousSources'] != prior.PRICING_SOURCES
            or record['sources'].keys() != prior.PRICING_SOURCES.keys() or record['matrix']['complete'] is not True):
        raise ValueError('retail review does not match checkout')
    subprocess.run(['git', '--no-replace-objects', 'merge-base', '--is-ancestor', prior.FIX, revision],
                   cwd=repo, check=True)
    prior._verify_sources(repo, prior.PRICING, prior.PRICING_SOURCES)
    prior._verify_sources(repo, revision, record['sources'])
    if revision == SENDER_REVISION:
        if (record.get('referenceHead') != REVISION or record.get('referenceReview') != REVIEW
                or record['rollback']['previousCommit'] != REVISION or record['rollback']['liveRehearsal'] is not False):
            raise ValueError('unreviewed sender predecessor')
        subprocess.run(['git', '--no-replace-objects', 'merge-base', '--is-ancestor', REVISION, revision],
                       cwd=repo, check=True)
    if _file_digest(manifest) != record['manifestSha256']:
        raise ValueError('wrong retail asset manifest')
    for name, path in (('agency-hub', hub), ('agency-price-bridge', bridge), ('agency-queue-indexes', indexes)):
        if _file_digest(path) != trio[name]:
            raise ValueError('wrong retail artifact: ' + name)
    pins = []
    for role in prior.ROLES:
        slot_revision, path, digest = slots[role]
        if slot_revision != revision or digest != trio['new-api'] or _file_digest(path) != digest:
            raise ValueError('unreviewed retail producer: ' + role)
        pins.append(revision + ':' + digest)
    return '-X main.approvedRefundFleet=' + ','.join(pins)
