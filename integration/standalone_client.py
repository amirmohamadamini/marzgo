"""Keep the upstream monitor connected across two standalone node lifetimes."""
import asyncio
from contextlib import aclosing, asynccontextmanager
import json
from pathlib import Path
import sys
import time
from uuid import uuid4

from panel_client import (
    GetDB, Inbound, Node, NodeStatus, Service, User, connect_node, disconnect_node, fixture_node,
    record_user_usages, transport,
)
from app.config.env import TASKS_RECORD_USER_USAGES_INTERVAL
from vless_probe import probe

binary, inbound_port, origin = sys.argv[4:]
inbound = {
    "tag": "vpn0", "protocol": "vless", "listen": "127.0.0.1", "port": int(inbound_port),
    "settings": {"decryption": "none", "clients": []},
}


@asynccontextmanager
async def running_node():
    proc = await asyncio.create_subprocess_exec(binary)
    try:
        yield proc
    finally:
        if proc.returncode is None:
            proc.terminate()
            try:
                await asyncio.wait_for(proc.wait(), 8)
            except TimeoutError:
                proc.kill()
                await proc.wait()
                raise
        assert proc.returncode == 0, f"node exited with status {proc.returncode}"


async def await_access(proc, key):
    # A fresh request to the second account proves replay even when the old
    # monitor still says "synced" at the instant of process replacement.
    async with asyncio.timeout(45):
        while True:
            assert proc.returncode is None, f"node exited with status {proc.returncode}"
            try:
                await asyncio.to_thread(probe, origin, inbound, key)
            except (OSError, AssertionError):
                await asyncio.sleep(.25)
            else:
                return


async def poll_usage():
    # The production panel polls stats. On grpcio this also wakes an IDLE channel.
    while True:
        await asyncio.sleep(TASKS_RECORD_USER_USAGES_INTERVAL)
        await record_user_usages()


async def exercise_logs(client, key):
    async def until(stream, match):
        async for line in stream:
            if match(line):
                return line
        raise AssertionError("Xray log stream ended")

    def accepted(line):
        return "accepted" in line and origin in line

    def banner(line):
        return line.startswith("Xray ")

    async with asyncio.timeout(12), aclosing(client.get_logs("xray", True)) as buffered:
        await until(buffered, banner)
        past = await until(buffered, accepted)

        async with aclosing(client.get_logs("xray", False)) as live:
            def new_access(line):
                assert not banner(line) and line != past, f"unexpected replay: {line!r}"
                return accepted(line)

            # Allow the unmodified panel client to open its stream. Each probe
            # produces a distinct access log (Xray includes the source port).
            read = asyncio.create_task(until(live, new_access))
            try:
                while not read.done():
                    await asyncio.to_thread(probe, origin, inbound, key)
                    await asyncio.wait([read], timeout=.1)
                delivered = read.result()
                await until(buffered, lambda line: line == delivered)
            finally:
                read.cancel()
                await asyncio.gather(read, return_exceptions=True)

        # Closing one viewer must leave the other subscribed through restart.
        await client.restart_backend("xray", "", 1)
        await until(buffered, banner)
        await asyncio.to_thread(probe, origin, inbound, key)
        await until(buffered, accepted)
    print(f"{transport}: replay, live access logs and backend restart verified", flush=True)


async def exercise():
    source = {
        "log": {"access": "", "loglevel": "warning"},
        "inbounds": [inbound],
        "outbounds": [{"protocol": "freedom", "settings": {"finalRules": [
            {"action": "allow", "port": origin.split(":")[1]},
        ]}}],
    }
    Path("xray.json").write_text(json.dumps(source))
    first, second = str(uuid4()), str(uuid4())
    with GetDB() as db:
        node = fixture_node()
        service = Service(name="local", inbounds=[Inbound(
            tag="vpn0", protocol="vless", config=json.dumps(inbound), node=node,
        )])
        db.add(User(username="first", key=first, services=[service]))
        db.commit()
        node_id, service_id = node.id, service.id
        client = await connect_node(node)

    poll = asyncio.create_task(poll_usage())
    try:
        async with running_node() as proc:
            # Avoid filling the log tail with rejected probes while the TLS
            # listener is still waiting for the first panel connection.
            async with asyncio.timeout(45):
                while not client.synced:
                    await asyncio.sleep(.05)
            await await_access(proc, first)
            await exercise_logs(client, first)
            with GetDB() as db:
                # Only a new monitor snapshot can install this database change.
                db.add(User(username="second", key=second, services=[db.get(Service, service_id)]))
                db.commit()
        started = time.monotonic()
        async with running_node() as proc:
            await await_access(proc, second)
            await asyncio.to_thread(probe, origin, inbound, first)
            assert client.synced
            with GetDB() as db:
                assert db.get(Node, node_id).status == NodeStatus.healthy
            print(f"{transport}: both credentials passed after immediate restart "
                  f"in {time.monotonic() - started:.3f}s", flush=True)
    finally:
        poll.cancel()
        await asyncio.gather(poll, return_exceptions=True)
        await disconnect_node(client)


asyncio.run(exercise())
