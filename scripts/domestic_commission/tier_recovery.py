"""Offline build input for one approved Hub recovery. Never invokes Docker or SQL."""
import hashlib
from pathlib import Path
import re
import subprocess

FIX = '10ea488541f2e268270984638ea3ad911f72dbca'
ROLES = ('blue', 'green', 'standby')

# The domestic replay fix preserves the original paid share for repeat
# settlement verification. Only this exact build has passed the tier refund
# and replay checks; even descendants require their own producer review.
PAID_REPLAY = '98c513cb90b0b013bd2fc041f9775805c71e5bf2'
PAID_REPLAY_BINARY = 'ba998cc68a5b279efc99a3caf176c1504569274acddf25c0bdb4a1d64b99f087'

# Itemized reversals and cumulative tier rounding must travel together. The
# ordinary Hub artifact is a compatibility input, never the recovery binary.
PRICING = '7266dc24c6d73db3c627d0f7f6aa0d762ce51834'
PRICING_BINARY = '244e4d65caa1da89f2ad44afe1f0495c2d838fba4163ee1447c68f5a33bf4ab0'
PRICING_HUB = '6f8cf2411b6586b5d70c09b61dd5be9ef5eb0d4afe4d1bb594697c48a81516f4'
PRICING_SOURCES = {
    'pkg/agencycontract': '76fdaeaa604efea83c5337726d558dd9ee927ad5',
    'pkg/agencyhub': 'af176fcdd2f065b9f7918e50e7a0a11e6e73f1a6',
    'service/agency_gateway.go': 'a2dc0d5644aa9a8ee54d1d45ed015c3aa931bbb9',
    'service/agency_billing_session.go': 'da857e6dee6ebf1c0efbbb60d70c4cb3747ffa00',
    'model/agency_component_refund.go': 'd2374048c9d4599a805edf25664f0ce013765188',
    'model/agency_billing_journal.go': 'b6aea46e56fa5eb6856054fc7d17c2eaa765f9b9',
}


def _verify_pricing_pair(repo, slots, hub):
    if not hub or any(rev != PRICING or sha != PRICING_BINARY for rev, _, sha in slots.values()):
        raise ValueError('pricing requires three identical reviewed producers and the matching Hub')
    rows = subprocess.check_output(['git', '--no-replace-objects', 'ls-tree', '-z', PRICING,
                                    '--', *PRICING_SOURCES], cwd=repo).decode('ascii').split('\0')
    expected = {('100644 blob ' if name.endswith('.go') else '040000 tree ') + oid + '\t' + name
                for name, oid in PRICING_SOURCES.items()}
    if len(rows) != len(expected) + 1 or rows[-1] or set(rows[:-1]) != expected:
        raise ValueError('unreviewed tier refund sources')
    with Path(hub).open('rb') as src:
        if hashlib.file_digest(src, 'sha256').hexdigest() != PRICING_HUB:
            raise ValueError('unreviewed pricing Hub artifact')


def refund_fleet_ldflag(repo, slots, *, pricing_hub=None):
    """Supply the verified product checkout and three independently approved release artifacts.

    Each role maps to (commit, extracted executable, manifest sha256). The release
    process must verify manifest provenance and handle deployment locking separately.
    For PRICING only, supply pricing_hub extracted from the paired ordinary Hub image.
    """
    if set(slots) != set(ROLES):
        raise ValueError('exactly three reviewed product Gateway slots required')
    pricing = any(rev == PRICING for rev, _, _ in slots.values())
    if pricing:
        _verify_pricing_pair(repo, slots, pricing_hub)
    elif pricing_hub is not None:
        raise ValueError('pricing Hub requires its exact Gateway release')
    pins = []
    for role in ROLES:
        revision, binary, expected = slots[role]
        if not re.fullmatch('[0-9a-f]{40}', revision) or not re.fullmatch('[0-9a-f]{64}', expected):
            raise ValueError('full release identities required')
        subprocess.run(['git', '--no-replace-objects', 'merge-base', '--is-ancestor', FIX, revision], cwd=repo, check=True)
        if not pricing:
            paths = ['pkg/agencycontract']
            if revision == PAID_REPLAY and expected != PAID_REPLAY_BINARY:
                raise ValueError('unreviewed paid replay build')
            if revision != PAID_REPLAY:
                paths.extend(('service/agency_gateway.go', 'service/agency_billing_session.go'))
            subprocess.run(['git', '--no-replace-objects', 'diff', '--quiet', '--no-ext-diff', FIX, revision,
                            '--', *paths], cwd=repo, check=True)
        with Path(binary).open('rb') as src:
            if hashlib.file_digest(src, 'sha256').hexdigest() != expected:
                raise ValueError('Gateway artifact does not match approved manifest')
        pins.append(revision + ':' + expected)
    return '-X main.approvedRefundFleet=' + ','.join(pins)
