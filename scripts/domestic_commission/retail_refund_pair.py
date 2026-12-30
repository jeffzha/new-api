"""Exact CN retail refund producer evidence. Offline only; never issues recovery or routes traffic."""
import hashlib
import json
from pathlib import Path
import subprocess

import tier_recovery as prior


REVISION = '9a7d999d1a792ead371c2dc8a14746d39d32ff67'
REVIEW = 'e3e3923aea0d65ced32ddfb402dd501769014b58eb0921ab34dac0a353313417'
SCOPE = 'tenant_37d7eee224105e97/gateway-production'


def _file_digest(path):
    if not path or Path(path).is_symlink() or not Path(path).is_file():
        raise ValueError('missing or indirect release artifact')
    with Path(path).open('rb') as src:
        return hashlib.file_digest(src, 'sha256').hexdigest()


def refund_fleet_ldflag(repo, slots, *, scope, review, hub, bridge, indexes, manifest):
    """Require a full retail trio. Use the original tier_recovery API for the old trio."""
    if set(slots) != set(prior.ROLES) or scope != SCOPE or not review:
        raise ValueError('one complete domestic retail trio required')
    raw = Path(review).read_bytes()
    if hashlib.sha256(raw).hexdigest() != REVIEW:
        raise ValueError('wrong retail review')
    record = json.loads(raw)
    site = record['site']
    trio = record['artifacts']
    tree = subprocess.check_output(['git', '--no-replace-objects', 'rev-parse', REVISION + '^{tree}'],
                                   cwd=repo).decode('ascii').strip()
    if (record['schema'] != 'domestic-retail-refund-compat-v1' or record['commit'] != REVISION
            or record['base'] != prior.PRICING or record['fixAncestor'] != prior.FIX or record['tree'] != tree
            or site['tenant'] + '/' + site['gateway'] != scope or record['previousSources'] != prior.PRICING_SOURCES
            or record['sources'].keys() != prior.PRICING_SOURCES.keys() or record['matrix']['complete'] is not True):
        raise ValueError('retail review does not match checkout')
    subprocess.run(['git', '--no-replace-objects', 'merge-base', '--is-ancestor', prior.FIX, REVISION],
                   cwd=repo, check=True)
    prior._verify_sources(repo, prior.PRICING, prior.PRICING_SOURCES)
    prior._verify_sources(repo, REVISION, record['sources'])
    if _file_digest(manifest) != record['manifestSha256']:
        raise ValueError('wrong retail asset manifest')
    for name, path in (('agency-hub', hub), ('agency-price-bridge', bridge), ('agency-queue-indexes', indexes)):
        if _file_digest(path) != trio[name]:
            raise ValueError('wrong retail artifact: ' + name)
    pins = []
    for role in prior.ROLES:
        revision, path, digest = slots[role]
        if revision != REVISION or digest != trio['new-api'] or _file_digest(path) != digest:
            raise ValueError('unreviewed retail producer: ' + role)
        pins.append(revision + ':' + digest)
    return '-X main.approvedRefundFleet=' + ','.join(pins)
