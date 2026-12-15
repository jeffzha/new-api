"""Read-only PostgreSQL witness for the domestic pre-drain-protocol Hub."""
import ipaddress
import json
import os
from pathlib import Path
import socket


def _hub_sockets(pid, sources, server, port):
    # Linux /proc/PID/net is namespace-wide. Only consider the pinned Hub's FDs.
    proc = Path('/proc', str(pid))
    sockets = set()
    for fd in (proc / 'fd').iterdir():
        try:
            link = os.readlink(fd)
        except FileNotFoundError:
            continue
        if link.startswith('socket:['):
            sockets.add(link[8:-1])
    result = set()
    remote = socket.inet_aton(server)[::-1].hex().upper() + f':{port:04X}'
    for row in (proc / 'net/tcp').read_text().splitlines()[1:]:
        fields = row.split()
        if fields[9] not in sockets or fields[2] != remote:
            continue
        address, client = fields[1].split(':')
        source = socket.inet_ntoa(bytes.fromhex(address)[::-1])
        if source not in sources or fields[3] != '01':
            raise ValueError('unexpected legacy PostgreSQL socket')
        result.add((source, int(client, 16)))
    if not result:
        raise ValueError('no direct legacy PostgreSQL sockets')
    return result


class PostgresExit:
    """One observation per pinned process. No polling, cancellation or writes."""
    def __init__(self, query, *, sources, server, port, database):
        if not isinstance(sources, (tuple, list)) or not sources or len(set(sources)) != len(sources):
            raise ValueError('all unique legacy Hub source addresses required')
        for addr in (*sources, server):
            ip = ipaddress.IPv4Address(addr)
            if str(ip) != addr or not ip.is_private or ip.is_unspecified or ip.is_multicast:
                raise ValueError('expected private direct IPv4 endpoints')
        if (server in sources or type(port) is not int or not 0 < port < 65536
                or not isinstance(database, str) or not database.strip()):
            raise ValueError('invalid direct PostgreSQL endpoint')
        self.query = query
        self.sources, self.server, self.port, self.database = frozenset(sources), server, port, database
        self.cluster = None
        self.readers = set()
        self.backends = set()

    def check_addresses(self, node):
        networks = node['NetworkSettings']['Networks'].values()
        addresses = [n['IPAddress'] for n in networks]
        if (set(addresses) != self.sources or len(addresses) != len(self.sources)
                or any(n.get('GlobalIPv6Address') for n in networks)):
            raise ValueError('legacy Hub address inventory changed')

    def _sample(self):
        # Only validated IPv4 and observed positive integer PIDs enter the SQL.
        pids = ','.join(str(pid) for pid, _ in sorted(self.backends)) or '0'
        sources = ','.join(f"inet '{ip}'" for ip in sorted(self.sources))
        row = json.loads(self.query(f"""
            SELECT json_build_array(
                (SELECT system_identifier::text FROM pg_catalog.pg_control_system()),
                pg_postmaster_start_time(), current_database(), current_setting('port')::int,
                (SELECT oid::bigint FROM pg_catalog.pg_database WHERE datname=current_database()),
                NOT pg_is_in_recovery() AND pg_has_role('pg_read_all_stats','USAGE')
                    AND current_setting('transaction_read_only') = 'on',
                pg_backend_pid(), (SELECT backend_start FROM pg_catalog.pg_stat_activity WHERE pid=pg_backend_pid()),
                COALESCE(json_agg(json_build_array(pid,backend_start,datname,host(client_addr),client_port,
                    backend_type='client backend' AND state='idle' AND xact_start IS NULL)), '[]'::json))
            FROM pg_catalog.pg_stat_activity
            WHERE client_addr IN ({sources}) OR pid IN ({pids})
        """))
        system, start, db, port, db_oid, trusted, pid, connected, sessions = row
        reader = (pid, connected)
        if (not system or not start or db != self.database or not db_oid or port != self.port or trusted is not True
                or not pid or not connected or reader in self.readers or not isinstance(sessions, list)
                or (self.cluster is not None and self.cluster != row[:5])):
            raise ValueError('unverified or stale PostgreSQL observation')
        self.cluster = row[:5]
        self.readers.add(reader)
        return sessions

    def pin_idle(self, hub_pid):
        sockets = _hub_sockets(hub_pid, self.sources, self.server, self.port)
        sessions = self._sample()
        seen = {}
        for pid, start, db, addr, port, idle in sessions:
            if (type(pid) is not int or pid <= 0 or not start or db != self.database
                    or (addr, port) not in sockets or (addr, port) in seen or idle is not True):
                raise ValueError('busy or unowned legacy PostgreSQL session')
            seen[addr, port] = (pid, start)
        if set(seen) != sockets or sockets != _hub_sockets(hub_pid, self.sources, self.server, self.port):
            raise ValueError('legacy Hub PostgreSQL connections changed')
        self.backends.update(seen.values())

    def check_gone(self):
        if not self.backends or self._sample():
            raise ValueError('unverified or remaining legacy PostgreSQL sessions')
        return {'postgresExitObserved': True, 'observedBackends': len(self.backends)}
