"""Prove only the two domestic Gateway proxies change when pinning their resolver."""
import copy
import json
import re

from gateway_capture_plan import gateway_proxies, OLD
from gateway_caddy_recovery import adapted_source, normalize, read_active, sha, startup_state, inspect_caddy
from gateway_pin_zero_candidate import MARKER, require
from gateway_private_dns import inspect, verify_cold_start
from gateway_stage_fixed_resolver import IP, NAME, addresses, resolver_ok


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


def main():
    caddy = inspect_caddy()
    raw_marker = MARKER.read_bytes()
    marker = json.loads(raw_marker)
    raw = read_active()
    verify_cold_start(marker, caddy, raw)
    _, source, _, _ = startup_state(caddy)
    candidate = startup_with_resolver(source)
    adapted = adapted_source(candidate)
    expected = check_equivalence(json.loads(raw), adapted)
    resolver = inspect(NAME)
    require(resolver_ok(resolver, IP, fixed=True), 'The staged fixed resolver is not ready')
    require(addresses(marker['caddy'], IP, 'new-api') == list(OLD) and
            addresses(marker['caddy'], IP, 'new-api-green') == [OLD[1]], 'The resolver is not serving the old pool')
    require(read_active() == raw and MARKER.read_bytes() == raw_marker and
            startup_state(inspect_caddy())[1] == source, 'Production inputs changed during the comparison')
    print(json.dumps({'ready': True, 'readOnly': True, 'changedTraffic': False, 'normalizedUnrelatedChanges': 0,
                      'gatewayProxiesChanged': len(gateway_proxies(expected)), 'resolverId': resolver['Id'],
                      'markerSha256': sha(raw_marker), 'previousStartupSha256': sha(source),
                      'previousActiveSha256': sha(raw.strip()), 'candidateStartupSha256': sha(candidate)}))


if __name__ == '__main__':
    main()
