"""Exercise the upstream config PUT handler on 3,000 database users and three inbounds."""
import asyncio
import atexit
from copy import deepcopy
import json
from pathlib import Path
import socket
import subprocess
import sys
import time
from types import SimpleNamespace
from uuid import UUID, uuid4

from fastapi import HTTPException
from grpc import RpcError
from grpclib.exceptions import GRPCError

# Reuse the panel imports, migrations and disposable DB setup.
from panel_client import GetDB, Inbound, Node, NodeStatus, Service, User, marznode, panel_port, transport
from app.models.node import BackendConfig
from app.routes.node import alter_node_xray_config

origin, api, binary = sys.argv[4:]
count = 3000
source = Path("xray.json")


def probe(inbound, key):
    """Send a fresh authenticated VLESS request to the fixture HTTP origin."""
    path = f"/{uuid4()}"
    host, port = origin.split(":")
    header = (b"\0" + UUID(key).bytes + b"\0\1"
              + int(port).to_bytes(2, "big") + b"\1" + socket.inet_aton(host))
    request = f"GET {path} HTTP/1.0\r\nHost: localhost\r\nConnection: close\r\n\r\n".encode()
    with socket.create_connection(("127.0.0.1", inbound["port"]), timeout=2) as conn:
        conn.sendall(header + request)
        with conn.makefile("rb") as stream:
            assert stream.read(2) == b"\0\0"
            status = stream.readline()
            assert status.startswith(b"HTTP/1.") and b" 200 " in status, status
            headers = bytearray(status)
            while line := stream.readline():
                headers.extend(line)
                if line == b"\r\n":
                    break
            assert stream.read(len(path)) == path.encode()
    return len(request) + len(headers) + len(path)


async def exercise():
    original = source.read_text()
    inbounds = json.loads(original)["inbounds"]
    with GetDB() as db:
        node = Node(name="fixture", address="127.0.0.1", port=panel_port,
                    connection_backend=transport)
        service = Service(name="local", inbounds=[
            Inbound(tag=i["tag"], config=json.dumps(i), protocol="vless", node=node)
            for i in inbounds
        ])
        db.add_all([
            User(id=i, username=f"user{i}", key=f"00000000-0000-0000-0000-{i:012x}",
                 services=[service])
            for i in range(1, count + 1)
        ])
        db.commit()
        certificate = SimpleNamespace(key="", certificate="")
        if transport == "grpclib":
            certificate.key = Path("key.pem").read_text()
            certificate.certificate = Path("cert.pem").read_text()
        await marznode.operations.add_node(node, certificate)
        node_id = node.id

    client = marznode.nodes[node_id]

    async def save(candidate):
        return await alter_node_xray_config(
            node_id, "xray", None, BackendConfig(config=json.dumps(candidate), format=1)
        )

    async def verify(candidate, key):
        assert (await client.get_backend_stats("xray")).running
        assert await client.get_backend_config("xray") == (candidate, 1)
        assert source.read_text() == candidate
        traffic = 0
        for inbound in inbounds:
            traffic += probe(inbound, key)
            output = subprocess.check_output([
                binary, "api", "inboundusercount", f"--server={api}", f'-tag={inbound["tag"]}'
            ], timeout=3)
            assert json.loads(output)["count"] == count, output
        return traffic

    try:
        async with asyncio.timeout(25):
            while not client.synced:
                await asyncio.sleep(.02)
        users = client.list_users()
        assert len(users) == count and all(len(u["inbounds"]) == 3 for u in users)
        last_key = users[-1]["key"]
        traffic = await verify(original, last_key)

        candidate = json.loads(original)
        candidate["log"] = {"access": str(Path("new-access.log").resolve())}
        started = time.monotonic()
        assert await save(candidate) == {}
        elapsed = time.monotonic() - started
        traffic += probe(inbounds[-1], last_key)
        print(f"valid config PUT {elapsed:.3f}s; last user verified at "
              f"{time.monotonic() - started:.3f}s", flush=True)
        assert elapsed < 5
        with GetDB() as db:
            assert db.get(Node, node_id).status == NodeStatus.healthy
        traffic += await verify(json.dumps(candidate), last_key)
        assert Path("new-access.log").stat().st_size > 0

        invalid = deepcopy(candidate)
        invalid["outbounds"][0]["protocol"] = "missing-protocol"
        # The occupied metrics listener passes Xray -test and fails at real startup.
        occupied = dict(candidate, metrics={"tag": "metrics", "listen": origin})
        for stage, bad in [("preflight", invalid), ("startup", occupied)]:
            started = time.monotonic()
            try:
                await save(bad)
            except HTTPException as exc:
                assert exc.status_code == 502 and isinstance(exc.__context__, (RpcError, GRPCError)), exc
            else:
                raise AssertionError(f"panel accepted bad config at {stage}")
            with GetDB() as db:
                assert db.get(Node, node_id).status == NodeStatus.unhealthy
            print(f"{stage} rejection in {time.monotonic() - started:.3f}s", flush=True)
            traffic += await verify(json.dumps(candidate), last_key)
        corrected = dict(candidate, log={"access": str(Path("corrected.log").resolve())})
        assert await save(corrected) == {}
        with GetDB() as db:
            assert db.get(Node, node_id).status == NodeStatus.healthy
        traffic += await verify(json.dumps(corrected), last_key)
        assert Path("corrected.log").stat().st_size > 0

        # Collect the retained generations and the live counters exactly once.
        billed = 0
        for _ in range(4):
            batch = [s for s in await client.fetch_users_stats() if s.usage]
            if not batch:
                break
            assert all(s.uid == users[-1]["id"] for s in batch), batch
            billed += sum(s.usage for s in batch)
        else:
            raise AssertionError("usage did not drain")
        assert billed == traffic, (billed, traffic)
        print(f"verified {traffic} bytes across edit and rollback", flush=True)
    finally:
        if client._streaming_task:
            client._streaming_task.cancel()
        await marznode.operations.remove_node(node_id)
        if transport == "grpcio":
            atexit.unregister(client._close_channel)


asyncio.run(exercise())
