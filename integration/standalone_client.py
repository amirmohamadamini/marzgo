"""Keep the upstream monitor connected across two standalone node lifetimes."""
import asyncio
import atexit
from contextlib import asynccontextmanager
import json
from pathlib import Path
import sys
import time
from types import SimpleNamespace
from uuid import uuid4

from panel_client import (
    GetDB, Inbound, Node, NodeStatus, Service, User, marznode, panel_port,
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


async def exercise():
    source = {
        "inbounds": [inbound],
        "outbounds": [{"protocol": "freedom", "settings": {"finalRules": [
            {"action": "allow", "port": origin.split(":")[1]},
        ]}}],
    }
    Path("xray.json").write_text(json.dumps(source))
    first, second = str(uuid4()), str(uuid4())
    with GetDB() as db:
        node = Node(name="fixture", address="127.0.0.1", port=panel_port,
                    connection_backend=transport)
        service = Service(name="local", inbounds=[Inbound(
            tag="vpn0", protocol="vless", config=json.dumps(inbound), node=node,
        )])
        db.add(User(username="first", key=first, services=[service]))
        db.commit()
        node_id, service_id = node.id, service.id
        cert = SimpleNamespace(key="", certificate="")
        if transport == "grpclib":
            cert.key = Path("key.pem").read_text()
            cert.certificate = Path("cert.pem").read_text()
        await marznode.operations.add_node(node, cert)

    client = marznode.nodes[node_id]
    poll = asyncio.create_task(poll_usage())
    try:
        async with running_node() as proc:
            await await_access(proc, first)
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
        if client._streaming_task:
            client._streaming_task.cancel()
        await marznode.operations.remove_node(node_id)
        if transport == "grpcio":
            atexit.unregister(client._close_channel)


asyncio.run(exercise())
