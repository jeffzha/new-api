"""Build and verify a private rollback inventory; never run or replace a service."""
from copy import deepcopy
import ipaddress
import json
import os
from pathlib import Path
import re
import stat

import gateway_joint_canary as j


ROLES = ('blue', 'green', 'fallback', 'state-blue', 'state-green', 'worker')
BACK = 'new-api-seedance_backend'
EDGE = 'new-api-seedance_edge'


def _require(ok, msg):
    if not ok:
        raise ValueError('Domestic recovery: ' + msg)


def _encode(obj):
    return json.dumps(obj, sort_keys=True, separators=(',', ':'), allow_nan=False).encode()


def _name(role, revision):
    if role in j.fleet.SLOTS:
        return 'cn-gateway-' + revision[:9] + '-' + ('reserve' if role == 'fallback' else role)
    return 'cn-agency-' + revision[:9] + '-' + role


def _mounts(node):
    mounts = node['Mounts']
    host = node['HostConfig']
    declared = {v['Target']: v for v in host['Mounts']}
    _require(len(mounts) == len(declared) == len(host['Mounts']) and len(mounts) > 0
             and not host.get('Binds') and not host.get('VolumesFrom'), 'unknown mount source')
    for m in mounts:
        src = declared.pop(m['Destination'])
        _require(src['Type'] == m['Type'] and src.get('ReadOnly', False) is not m['RW']
                 and type(src.get('ReadOnly', False)) is bool and type(m['RW']) is bool
                 and m['Type'] in ('volume', 'bind') and bool(src['Source'])
                 and src['Source'] == (m['Name'] if m['Type'] == 'volume' else m['Source']),
                 'mount mismatch')


def _spec(node, pin, role, networks, fixed):
    cfg = node['Config']
    host = node['HostConfig']
    status = node['State']
    _require([node['Image'], node['Id'], j._sha(_encode(cfg)), j._sha(_encode(host))] == pin
             and re.fullmatch('sha256:[0-9a-f]{64}', node['Image']) and cfg['Image'] == node['Image']
             and re.fullmatch('[0-9a-f]{64}', node['Id']) and status['Running'] is True
             and status['Health']['Status'] == 'healthy' and not status['Paused'] and not status['Restarting']
             and status['Pid'] > 1 and not node['RestartCount'] and not host['Privileged']
             and not host['AutoRemove'] and not host.get('PortBindings') and not host['PublishAllPorts']
             and host['NetworkMode'] == BACK and host['RestartPolicy'] == {'Name': 'unless-stopped', 'MaximumRetryCount': 0}
             and node['Path'] == ('/new-api' if role in j.fleet.SLOTS else '/agency-hub'), 'instance drift')
    _mounts(node)
    nets = node['NetworkSettings']['Networks']
    _require(set(nets) == set(networks) == {BACK, EDGE}, 'unknown networks')
    endpoints = {}
    for key, endpoint in nets.items():
        network = networks[key]
        address = ipaddress.IPv4Address(endpoint['IPAddress'])
        pool, = network['IPAM']['Config']
        subnet = ipaddress.ip_network(pool['Subnet'])
        live = network['Containers'][node['Id']]
        _require(endpoint['NetworkID'] == network['Id'] and network['Name'] == key
                 and network['Driver'] == 'bridge' and network['Scope'] == 'local'
                 and not endpoint.get('Aliases') and not endpoint.get('Links')
                 and live['Name'] == node['Name'][1:] and live['IPv4Address'] == f'{address}/{subnet.prefixlen}'
                 and address.is_private and address in subnet and address not in (subnet.network_address, subnet.broadcast_address)
                 and str(address) != pool['Gateway'] and not endpoint.get('GlobalIPv6Address')
                 and (endpoint.get('IPAMConfig') == {'IPv4Address': str(address)}
                      or (not fixed and not endpoint.get('IPAMConfig'))), 'address not bound')
        endpoints[key] = {'IPAMConfig': {'IPv4Address': str(address)}}
    payload = deepcopy(cfg)
    payload.update(HostConfig=deepcopy(host), NetworkingConfig={'EndpointsConfig': endpoints})
    return {'previousId': node['Id'], 'createPayload': payload}


def inventory(record, nodes, networks, *, pins, scanner, background, bridge_ids, candidate=False):
    """In memory only. Contains credentials; never print, transfer or commit the return value."""
    revision = j.fleet.RETAIL if candidate else j.fleet.OUTBOX_PAIR[0]
    roles = j.fleet.SLOTS if candidate else ROLES
    names = {_name(r, revision) for r in roles}
    _require(type(candidate) is bool and set(nodes) == set(pins) == names and record['site'] == 'gateway-production'
             and record['network'] == EDGE and record['refundFix'] == j.fleet.FIX
             and record['reserveRoute'] == _name('fallback', revision) and scanner
             and background == _name('blue', j.fleet.OUTBOX_PAIR[0]), 'wrong release identity')
    if not candidate:
        _require(set(bridge_ids) == {'deliver', 'binding-watch', 'project', 'review'}
                 and set(bridge_ids.values()) == {nodes[_name('worker', revision)]['Id']}, 'wrong Hub binding')
    output, owners = {}, []
    for role in roles:
        name = _name(role, revision)
        n = nodes[name]
        cfg = n['Config']
        _require(n['Name'] == '/'+name and cfg['Labels']['org.opencontainers.image.revision'] == revision,
                 'wrong revision')
        output[name] = _spec(n, pins[name], role, networks, candidate)
        values = cfg['Env']
        env = dict(v.split('=', 1) for v in values)
        _require(len(values) == len(env), 'ambiguous environment')
        if env.get('OPS_PUSH_RELEASE_OWNER') == scanner:
            owners.append(name)
        if role in j.fleet.SLOTS:
            slot = record['slots'][role]
            _require(slot['revision'] == revision and slot['container'] == name and slot['containerId'] == n['Id']
                     and slot['imageId'] == n['Image'] and slot['readyForTraffic'] is True
                     and slot['address'] == n['NetworkSettings']['Networks'][EDGE]['IPAddress'], 'wrong route')
    _require(owners == ([] if candidate else [background]) and len({v['previousId'] for v in output.values()}) == len(roles),
             'unexpected scanner')
    return output


def seal(folder, data, *, handles, observe):
    """Under five locks, save once in a new private directory, re-read and re-observe.

    A file alone is not approval. Retain failed writes for review. Return only a digest.
    """
    j._locks(handles)
    identity = j._directory(folder)
    _require(stat.S_IMODE(folder.stat().st_mode) == 0o700, 'non-private folder')
    raw = _encode(data)
    _require(0 < len(raw) < 1 << 20 and _encode(observe()) == raw, 'changed before save')
    j._locks(handles)
    path = folder / 'recreation.private.json'
    fd = os.open(path, os.O_CREAT | os.O_EXCL | os.O_WRONLY | os.O_NOFOLLOW, 0o400)
    with os.fdopen(fd, 'wb') as f:
        f.write(raw)
        f.flush()
        os.fsync(f.fileno())
    fd = os.open(folder, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        os.fsync(fd)
    finally:
        os.close(fd)
    digest = j._sha(raw)
    _require(j._directory(folder) == identity and stat.S_IMODE(path.lstat().st_mode) == 0o400
             and j.fleet.read_record(path, digest) == data and _encode(observe()) == raw,
             'unconfirmed source')
    j._locks(handles)
    return digest
