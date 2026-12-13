#!/usr/bin/env python3
"""A bounded, opaque TCP entry for the domestic commission mTLS source.

The entry never opens TLS or interprets financial messages. Every accepted
connection pins exactly one approved endpoint. Atomic routing changes affect
only later connections; a failed target never falls back to another source.
"""
import argparse
import asyncio
import contextlib
import datetime
import hashlib
import ipaddress
import json
import os
from pathlib import Path
import signal
import socket
import stat
import sys
import tempfile


MAX_CONFIG_BYTES = 8192


class ConfigurationError(Exception):
    pass


def read_object(path):
    path = Path(path)
    # Production files are root-owned 0600 and their parent is root-owned 0700.
    # Refuse a symlink or a file writable by another identity.
    info = path.lstat()
    if not stat.S_ISREG(info.st_mode) or info.st_mode & 0o022:
        raise ConfigurationError("configuration must be a protected regular file")
    if info.st_size > MAX_CONFIG_BYTES:
        raise ConfigurationError("configuration exceeds the fixed size bound")
    with path.open("rb") as source:
        raw = source.read(MAX_CONFIG_BYTES + 1)
    if len(raw) > MAX_CONFIG_BYTES:
        raise ConfigurationError("configuration exceeds the fixed size bound")
    try:
        value = json.loads(raw)
    except (ValueError, UnicodeError) as exc:
        raise ConfigurationError("configuration is not valid JSON") from exc
    if not isinstance(value, dict):
        raise ConfigurationError("configuration must be an object")
    return value, hashlib.sha256(raw).hexdigest()


def bounded_int(value, lower, upper):
    if type(value) is not int or not lower <= value <= upper:
        raise ConfigurationError("integer is outside its permitted bound")
    return value


def endpoint(value):
    if not isinstance(value, dict) or set(value) != {"host", "port"}:
        raise ConfigurationError("endpoint must contain an exact host and port")
    host = value["host"]
    if not isinstance(host, str):
        raise ConfigurationError("endpoint requires a private literal IP")
    try:
        address = ipaddress.ip_address(host)
    except ValueError as exc:
        raise ConfigurationError("endpoint requires a private literal IP") from exc
    # Explicit RFC1918/ULA or loopback only. is_private also includes special-use
    # addresses on some Python versions and is deliberately not used here.
    private = any(address in network for network in (
        ipaddress.ip_network("10.0.0.0/8"),
        ipaddress.ip_network("172.16.0.0/12"),
        ipaddress.ip_network("192.168.0.0/16"),
        ipaddress.ip_network("127.0.0.0/8"),
        ipaddress.ip_network("fc00::/7"),
        ipaddress.ip_network("::1/128"),
    ) if address.version == network.version)
    if not private or address.is_unspecified or address.is_multicast:
        raise ConfigurationError("endpoint requires a private literal IP")
    port = bounded_int(value["port"], 1, 65535)
    return str(address), port


def load_policy(path):
    value, digest = read_object(path)
    expected = {"schemaVersion", "listen", "targets", "maxConnections",
                "connectTimeoutSeconds", "idleTimeoutSeconds", "maxConnectionSeconds",
                "drainTimeoutSeconds"}
    if set(value) != expected or value["schemaVersion"] != 1:
        raise ConfigurationError("policy schema mismatch")
    listen = endpoint(value["listen"])
    targets = value["targets"]
    if not isinstance(targets, dict) or set(targets) != {"blue", "green"}:
        raise ConfigurationError("policy requires exactly blue and green targets")
    targets = {slot: endpoint(target) for slot, target in targets.items()}
    if targets["blue"] == targets["green"] or listen in targets.values():
        raise ConfigurationError("entry and both targets must be distinct")
    result = dict(value, listen=listen, targets=targets, sha256=digest)
    for field, lower, upper in (
        ("maxConnections", 1, 64),
        ("connectTimeoutSeconds", 1, 5),
        ("idleTimeoutSeconds", 10, 120),
        ("maxConnectionSeconds", 15, 300),
        ("drainTimeoutSeconds", 10, 300),
    ):
        result[field] = bounded_int(value[field], lower, upper)
    if result["drainTimeoutSeconds"] < result["maxConnectionSeconds"]:
        raise ConfigurationError("drain timeout must cover the maximum connection age")
    return result


def load_route(path, policy):
    value, _ = read_object(path)
    if set(value) != {"schemaVersion", "policySha256", "generation", "slot", "changedAtUTC"}:
        raise ConfigurationError("route schema mismatch")
    if value["schemaVersion"] != 1 or value["policySha256"] != policy["sha256"]:
        raise ConfigurationError("route is not bound to the running policy")
    bounded_int(value["generation"], 1, 2**53 - 1)
    if value["slot"] not in ("blue", "green"):
        raise ConfigurationError("route is not an approved slot")
    if not isinstance(value["changedAtUTC"], str):
        raise ConfigurationError("route timestamp is required")
    try:
        changed = datetime.datetime.fromisoformat(value["changedAtUTC"].replace("Z", "+00:00"))
    except ValueError as exc:
        raise ConfigurationError("route timestamp is invalid") from exc
    if changed.utcoffset() != datetime.timedelta(0):
        raise ConfigurationError("route timestamp must use UTC")
    return value


def atomic_write(path, value):
    path = Path(path)
    raw = (json.dumps(value, indent=2, sort_keys=True) + "\n").encode()
    descriptor, temporary = tempfile.mkstemp(prefix=".route-", dir=path.parent)
    try:
        os.fchmod(descriptor, 0o600)
        with os.fdopen(descriptor, "wb") as output:
            output.write(raw)
            output.flush()
            os.fsync(output.fileno())
        os.replace(temporary, path)
        parent = os.open(path.parent, os.O_RDONLY | os.O_DIRECTORY)
        try:
            os.fsync(parent)
        finally:
            os.close(parent)
    finally:
        with contextlib.suppress(FileNotFoundError):
            os.unlink(temporary)


def switch_route(policy_path, route_path, slot, expected_generation, apply=False):
    # A Linux advisory lock serializes operators; compare-and-swap protects
    # stale blue/green decisions. Existing service connections never take it.
    import fcntl

    policy = load_policy(policy_path)
    if slot not in policy["targets"]:
        raise ConfigurationError("requested slot is not approved")
    bounded_int(expected_generation, 0, 2**53 - 2)
    route_path = Path(route_path)
    lock_path = route_path.with_name(route_path.name + ".lock")
    descriptor = os.open(lock_path, os.O_RDWR | os.O_CREAT | os.O_NOFOLLOW, 0o600)
    with os.fdopen(descriptor, "r+b") as lock:
        try:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError as exc:
            raise ConfigurationError("another route operator is active") from exc
        if route_path.exists() or route_path.is_symlink():
            current = load_route(route_path, policy)
            generation = current["generation"]
        else:
            generation = 0
        if generation != expected_generation:
            raise ConfigurationError("route generation changed; reread before retry")
        target = policy["targets"][slot]
        # This is only a transport precheck. Root must separately verify the
        # exact mTLS identity and source behavior before selecting the target.
        try:
            with socket.create_connection(target, timeout=policy["connectTimeoutSeconds"]):
                pass
        except OSError as exc:
            raise ConfigurationError("approved target transport is unavailable") from exc
        prospective = {
            "schemaVersion": 1,
            "policySha256": policy["sha256"],
            "generation": generation + 1,
            "slot": slot,
            "changedAtUTC": datetime.datetime.now(datetime.timezone.utc).isoformat().replace("+00:00", "Z"),
        }
        if apply:
            atomic_write(route_path, prospective)
        return {"applied": apply, "route": prospective, "transportOnlyPrecheck": True}


class Entry:
    def __init__(self, policy, route_path):
        self.policy = policy
        self.route_path = Path(route_path)
        self.server = None
        self.connections = set()
        self.stopping = False
        self.accepted = 0
        self.rejected = 0

    @staticmethod
    async def close(writer):
        writer.close()
        with contextlib.suppress(ConnectionError, OSError):
            await writer.wait_closed()

    async def copy(self, reader, writer):
        while True:
            chunk = await asyncio.wait_for(reader.read(16384), self.policy["idleTimeoutSeconds"])
            if not chunk:
                if writer.can_write_eof():
                    writer.write_eof()
                    await writer.drain()
                return
            writer.write(chunk)
            await asyncio.wait_for(writer.drain(), self.policy["idleTimeoutSeconds"])

    async def handle(self, reader, writer):
        task = asyncio.current_task()
        if self.stopping or len(self.connections) >= self.policy["maxConnections"]:
            self.rejected += 1
            await self.close(writer)
            return
        self.connections.add(task)
        upstream = None
        pipes = []
        try:
            route = load_route(self.route_path, self.policy)
            target = self.policy["targets"][route["slot"]]
            upstream_reader, upstream = await asyncio.wait_for(
                asyncio.open_connection(*target, limit=32768), self.policy["connectTimeoutSeconds"])
            self.accepted += 1
            # No route reload or retry inside this connection. The TLS session,
            # request and reply remain bound to this exact source until EOF.
            pipes = [asyncio.create_task(self.copy(reader, upstream)),
                     asyncio.create_task(self.copy(upstream_reader, writer))]
            await asyncio.wait_for(asyncio.gather(*pipes), self.policy["maxConnectionSeconds"])
        except (OSError, ConnectionError, TimeoutError, ConfigurationError):
            self.rejected += 1
            # No peer address, TLS bytes, user content or credential in logs.
            print("financial-entry connection not completed", file=sys.stderr, flush=True)
        finally:
            for pipe in pipes:
                if not pipe.done():
                    pipe.cancel()
            if pipes:
                await asyncio.gather(*pipes, return_exceptions=True)
            if upstream is not None:
                await self.close(upstream)
            await self.close(writer)
            self.connections.discard(task)

    async def start(self):
        load_route(self.route_path, self.policy)
        self.server = await asyncio.start_server(self.handle, *self.policy["listen"],
                                                 limit=32768, backlog=32, reuse_address=True)

    async def shutdown(self):
        self.stopping = True
        if self.server is not None:
            self.server.close()
        if self.connections:
            done, pending = await asyncio.wait(list(self.connections),
                                               timeout=self.policy["drainTimeoutSeconds"])
            for task in pending:
                task.cancel()
            if pending:
                await asyncio.gather(*pending, return_exceptions=True)
        if self.server is not None:
            await self.server.wait_closed()
        return len(self.connections) == 0


async def serve(policy_path, route_path):
    policy = load_policy(policy_path)
    entry = Entry(policy, route_path)
    await entry.start()
    stop = asyncio.Event()
    loop = asyncio.get_running_loop()
    for signum in (signal.SIGTERM, signal.SIGINT):
        loop.add_signal_handler(signum, stop.set)
    print("financial-entry ready; opaque TLS pass-through", flush=True)
    await stop.wait()
    await entry.shutdown()
    print("financial-entry drained", flush=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("mode", choices=("serve", "switch", "inspect"))
    parser.add_argument("--policy", required=True)
    parser.add_argument("--route", required=True)
    parser.add_argument("--slot", choices=("blue", "green"))
    parser.add_argument("--expected-generation", type=int)
    parser.add_argument("--apply", action="store_true")
    args = parser.parse_args()
    try:
        if args.mode == "serve":
            if args.slot is not None or args.expected_generation is not None or args.apply:
                raise ConfigurationError("serve does not mutate routing")
            asyncio.run(serve(args.policy, args.route))
        elif args.mode == "inspect":
            if args.slot is not None or args.expected_generation is not None or args.apply:
                raise ConfigurationError("inspect does not mutate routing")
            policy = load_policy(args.policy)
            print(json.dumps({"route": load_route(args.route, policy), "tlsTermination": False}))
        else:
            if args.slot is None or args.expected_generation is None:
                raise ConfigurationError("switch requires exact slot and expected generation")
            print(json.dumps(switch_route(args.policy, args.route, args.slot,
                                         args.expected_generation, args.apply)))
    except (OSError, ConfigurationError) as exc:
        print("financial-entry refused: " + type(exc).__name__, file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
