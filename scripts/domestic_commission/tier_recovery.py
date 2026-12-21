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


def refund_fleet_ldflag(repo, slots):
    """Supply the verified product checkout and three independently approved release artifacts.

    Each role maps to (commit, extracted executable, manifest sha256). The release
    process must verify manifest provenance and handle deployment locking separately.
    """
    if set(slots) != set(ROLES):
        raise ValueError('exactly three reviewed product Gateway slots required')
    pins = []
    for role in ROLES:
        revision, binary, expected = slots[role]
        if not re.fullmatch('[0-9a-f]{40}', revision) or not re.fullmatch('[0-9a-f]{64}', expected):
            raise ValueError('full release identities required')
        subprocess.run(['git', '--no-replace-objects', 'merge-base', '--is-ancestor', FIX, revision], cwd=repo, check=True)
        # Always compare the contract with the original fix, even when the
        # two reviewed settlement files have an approved build exception.
        paths = ['pkg/agencycontract']
        if revision == PAID_REPLAY:
            if expected != PAID_REPLAY_BINARY:
                raise ValueError('unreviewed paid replay build')
        else:
            paths.extend(('service/agency_gateway.go', 'service/agency_billing_session.go'))
        subprocess.run(['git', '--no-replace-objects', 'diff', '--quiet', '--no-ext-diff', FIX, revision,
                        '--', *paths], cwd=repo, check=True)
        with Path(binary).open('rb') as src:
            if hashlib.file_digest(src, 'sha256').hexdigest() != expected:
                raise ValueError('Gateway artifact does not match approved manifest')
        pins.append(revision + ':' + expected)
    return '-X main.approvedRefundFleet=' + ','.join(pins)
