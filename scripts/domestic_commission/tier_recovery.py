"""Offline build input for one approved Hub recovery. Never invokes Docker or SQL."""
import hashlib
from pathlib import Path
import re
import subprocess

FIX = '10ea488541f2e268270984638ea3ad911f72dbca'
ROLES = ('blue', 'green', 'standby')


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
        # A revert also has FIX as an ancestor. Changes to the producer need
        # a fresh compatibility review before extending this one-off tool.
        subprocess.run(['git', '--no-replace-objects', 'diff', '--quiet', '--no-ext-diff', FIX, revision,
             '--', 'service/agency_gateway.go', 'pkg/agencycontract'], cwd=repo, check=True)
        with Path(binary).open('rb') as src:
            if hashlib.file_digest(src, 'sha256').hexdigest() != expected:
                raise ValueError('Gateway artifact does not match approved manifest')
        pins.append(revision + ':' + expected)
    return '-X main.approvedRefundFleet=' + ','.join(pins)
