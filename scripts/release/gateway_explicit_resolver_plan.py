"""Prove only the two domestic Gateway proxies change when pinning their resolver."""
import argparse
from contextlib import ExitStack
import copy
import fcntl
import json
from pathlib import Path
import re

from gateway_capture_plan import gateway_proxies, OLD
from gateway_caddy_recovery import (SOURCE, adapted_source, check_headroom, config_sha, durable_write,
                                    health, normalize, read_active, sha, stable_file, startup_state,
                                    inspect_caddy)
from gateway_pin_zero_candidate import DEPLOY, MARKER, SPACE_LOCK, require
from gateway_private_dns import docker, inspect, verify_cold_start
from gateway_stage_fixed_resolver import CORE_SHA, DNS_DIR, IP, NAME, ORIGINAL, EDGE, addresses, resolver_ok


def startup_with_resolver(source):
    # Both production entry paths import this single snippet. The adapted
    # configuration comparison below checks where the change actually landed.
    pattern = rb'(?m)^(\(new_api_backend\) \{\n(?:(?!^\}).)*?^([ \t]+)keepalive off\n)'
    matches = list(re.finditer(pattern, source, re.S))
    require(len(matches) == 1, 'Expected one shared Gateway transport in the startup source')
    match = matches[0]
    return source[:match.end()] + match[2] + b'resolvers ' + IP.encode() + b':53\n' + source[match.end():]


def check_equivalence(original, adapted):
    expected = copy.deepcopy(original)
    for proxy in gateway_proxies(expected):
        transport = proxy['transport']
        require('resolver' not in transport and transport.get('keep_alive', {}).get('enabled') is False,
                'Expected the original resolver and keepalive settings')
        transport['resolver'] = {'addresses': [IP + ':53']}
    require(normalize(expected, True) == normalize(adapted, False),
            'An unrelated route, transport or listener would change')
    return expected


def verify_startup_resolver(marker, caddy, raw, receipt):
    _, source, snippet, mounted = startup_state(caddy)
    running = json.loads(raw)
    adapted = adapted_source(source)
    resolver = inspect(NAME)
    require(receipt['ready'] is True and receipt['caddyId'] == caddy['Id'] and
            receipt['candidateStartupSha256'] == sha(source) and receipt['importSha256'] == sha(snippet) and
            receipt['resolverId'] == resolver['Id'] and receipt['startupConfigSha256'] == config_sha(adapted),
            'The persistent resolver proof no longer matches production')
    require(resolver_ok(resolver, IP, fixed=True) and sha((DNS_DIR / 'Corefile').read_bytes()) == CORE_SHA and
            marker['dns'] == ORIGINAL and Path(marker['dnsConfig']) == DNS_DIR, 'Private resolver runtime drifted')
    if running != adapted:
        require(sha(raw.strip()) == receipt['previousActiveSha256'] and
                sha(mounted) in (receipt['mountSha256'], receipt['candidateStartupSha256']),
                'Live ingress no longer matches the previous verified running configuration')
        check_equivalence(running, adapted)
        old = inspect(ORIGINAL)
        old_ip = old['NetworkSettings']['Networks'][EDGE]['IPAddress']
        nameserver = docker('exec', marker['caddy'], 'cat', '/etc/resolv.conf').splitlines()[0]
        require(resolver_ok(old, old_ip) and nameserver == b'nameserver ' + old_ip.encode(),
                'Running ingress lost its old private resolver; do not change traffic')
        for name in ('new-api', 'new-api-green'):
            require(addresses(marker['caddy'], old_ip, name) == addresses(marker['caddy'], IP, name),
                    'Old and persistent DNS disagree about the current pool')
    return IP


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--apply', action='store_true')
    parser.add_argument('--expect-source-sha256')
    parser.add_argument('--expect-active-sha256')
    parser.add_argument('--expect-candidate-sha256')
    parser.add_argument('--receipt-dir', type=Path)
    args = parser.parse_args()
    with ExitStack() as stack:
        for name in (DEPLOY / '.gateway-blue-green.lock', DEPLOY / '.ops-blue-green.lock', SPACE_LOCK):
            stream = stack.enter_context(name.open('rb'))
            fcntl.flock(stream, fcntl.LOCK_EX | fcntl.LOCK_NB)
        caddy = inspect_caddy()
        raw_marker = MARKER.read_bytes()
        marker = json.loads(raw_marker)
        raw = read_active()
        verify_cold_start(marker, caddy, raw)
        meta, source, snippet, mounted = startup_state(caddy)
        candidate = startup_with_resolver(source)
        adapted = adapted_source(candidate)
        expected = check_equivalence(json.loads(raw), adapted)
        resolver = inspect(NAME)
        require(resolver_ok(resolver, IP, fixed=True), 'The staged fixed resolver is not ready')
        require(addresses(marker['caddy'], IP, 'new-api') == list(OLD) and
                addresses(marker['caddy'], IP, 'new-api-green') == [OLD[1]], 'The resolver is not serving the old pool')
        require(read_active() == raw and MARKER.read_bytes() == raw_marker and
                startup_state(inspect_caddy())[1] == source, 'Production inputs changed during the comparison')
        result = {'ready': True, 'readOnly': not args.apply, 'changedTraffic': False, 'normalizedUnrelatedChanges': 0,
                  'gatewayProxiesChanged': len(gateway_proxies(expected)), 'resolverId': resolver['Id'],
                  'markerSha256': sha(raw_marker), 'previousStartupSha256': sha(source), 'caddyId': caddy['Id'],
                  'previousActiveSha256': sha(raw.strip()), 'candidateStartupSha256': sha(candidate),
                  'startupConfigSha256': config_sha(adapted), 'importSha256': sha(snippet), 'mountSha256': sha(mounted)}
        if args.apply:
            directory = args.receipt_dir
            require(directory and directory.is_absolute() and directory.resolve() == directory and
                    directory.is_relative_to(DEPLOY.parent / 'releases') and directory.parent.is_dir() and not directory.exists(),
                    'Provide a new evidence directory below the release root')
            require((args.expect_source_sha256, args.expect_active_sha256, args.expect_candidate_sha256) ==
                    (sha(source), sha(raw.strip()), sha(candidate)), 'Apply requires matching read-only proof')
            require(len(candidate) + 2 * len(source) < 1024 ** 2, 'Caddy inputs exceed the disk reservation')
            health()
            peak = check_headroom((str(directory.parent), str(DNS_DIR)))
            directory.mkdir(mode=0o700)
            durable_write(directory / 'Caddyfile.before', source)
            durable_write(directory / 'marker.before', raw_marker)
            durable_write(directory / 'Caddyfile.recovered', candidate)
            try:
                durable_write(SOURCE, candidate, meta, existing=source)
                verify_startup_resolver(marker, caddy, raw, result)
                require(read_active() == raw and MARKER.read_bytes() == raw_marker,
                        'Running ingress or marker changed while writing startup source')
                health()
                peak = max(peak, check_headroom((str(directory.parent), str(DNS_DIR))))
                result.update(startupWritten=True, ingressReloaded=False, peakCPU=peak)
                receipt = directory / 'ready.json'
                durable_write(receipt, json.dumps(result).encode())
                marker_meta, body = stable_file(MARKER)
                require(body == raw_marker, 'Routing marker changed before updating receipt')
                marker['fixedResolverStartupReceipt'] = str(receipt)
                durable_write(MARKER, (json.dumps(marker, indent=2) + '\n').encode(), marker_meta, existing=raw_marker)
            except Exception:
                current, body = stable_file(SOURCE)
                if body == candidate and MARKER.read_bytes() == raw_marker:
                    durable_write(SOURCE, source, current, existing=candidate)
                raise
        print(json.dumps(result))


if __name__ == '__main__':
    main()
