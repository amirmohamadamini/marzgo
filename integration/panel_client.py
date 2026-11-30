"""Drive the upstream panel monitor, accounting and quota jobs against disposable SQLite."""
import asyncio
import atexit
from contextlib import asynccontextmanager
import ctypes
from datetime import datetime, timedelta
import json
import os
from pathlib import Path
import sys
import types

from alembic import command
from alembic.config import Config

panel_root = Path(sys.argv[1]).resolve()
transport = sys.argv[2]
panel_port = int(sys.argv[3])
sys.path.insert(0, str(panel_root))
# Some standalone CPython distributions omit the private extension from which
# the upstream grpcio module imports only the platform's C INT_MAX.
try:
    import _testcapi
except ImportError:
    sys.modules["_testcapi"] = types.SimpleNamespace(
        INT_MAX=(1 << (8 * ctypes.sizeof(ctypes.c_int) - 1)) - 1
    )

db_path = Path.cwd() / "panel.sqlite"
assert not db_path.exists(), "run in a new temporary directory"
os.environ["SQLALCHEMY_DATABASE_URL"] = f"sqlite:///{db_path}"
os.environ.update(TELEGRAM_API_TOKEN="", WEBHOOK_ADDRESS="")
from app import marznode
from app.db import GetDB
from app.db.base import engine
from app.db.models import Backend, Inbound, InboundHost, Node, NodeUsage, Service, User
from app.models.node import NodeStatus
from app.tasks import record_user_usages, reset_user_data_usage, review_users

assert Path(engine.url.database) == db_path
config = Config(str(panel_root / "alembic.ini"))
config.set_main_option("script_location", str(panel_root / "app/db/migrations"))
command.upgrade(config, "head")


def fixture_node():
    return Node(name="fixture", address="127.0.0.1", port=panel_port,
                connection_backend=transport)


async def connect_node(node):
    cert = types.SimpleNamespace(key="", certificate="")
    if transport == "grpclib":
        cert.key = Path("key.pem").read_text()
        cert.certificate = Path("cert.pem").read_text()
    await marznode.operations.add_node(node, cert)
    return marznode.nodes[node.id]


@asynccontextmanager
async def running_node(binary):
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


async def disconnect_node(client):
    if client._streaming_task:
        client._streaming_task.cancel()
    await marznode.operations.remove_node(client.id)
    if transport == "grpcio":
        atexit.unregister(client._close_channel)


async def exercise():
    with GetDB() as db:
        node = fixture_node()
        inbound = Inbound(tag="vpn0", config='{"protocol":"vless"}',
                          protocol="vless", node=node)
        host = InboundHost(inbound=inbound, remark="custom", address="saved.example")
        service = Service(name="local", inbounds=[inbound])
        control = User(username="control", key="00000000-0000-0000-0000-000000000001",
                       services=[service])
        limited = User(username="limited", key="00000000-0000-0000-0000-000000001388",
                       services=[service], data_limit=300, data_limit_reset_strategy="day",
                       created_at=datetime.utcnow() - timedelta(days=2))
        db.add_all([control, limited])
        db.add(host)
        db.commit()
        node_id, inbound_id, host_id = node.id, inbound.id, host.id
        client = await connect_node(node)

    lifetime = {"limited": 0, "control": 0}
    limited_before_reset = 0

    async def record(step):
        # The Go proxy clients measure each authenticated HTTP request and response.
        received, limited_bytes, control_bytes = (await asyncio.to_thread(input)).split()
        assert received == step, (received, step)
        lifetime["limited"] += int(limited_bytes)
        lifetime["control"] += int(control_bytes)
        await record_user_usages()
        with GetDB() as db:
            for user in db.query(User):
                total = lifetime[user.username]
                current = total - (limited_before_reset if user.username == "limited" else 0)
                assert (user.used_traffic, user.lifetime_used_traffic) == (current, total), (
                    step, user.username, user.used_traffic, user.lifetime_used_traffic, current, total
                )
                assert sum(row.used_traffic for row in user.node_usages) == total
            assert sum(row.downlink for row in db.query(NodeUsage)) == sum(lifetime.values())
        assert not any(stat.usage for stat in await client.fetch_users_stats())

    try:
        async with asyncio.timeout(15):
            while not client.synced:
                await asyncio.sleep(.02)
        with GetDB() as db:
            assert db.get(Node, node_id).status == NodeStatus.healthy
            assert db.query(Backend.name, Backend.backend_type).one() == ("xray", "xray")
            saved = db.get(Inbound, inbound_id)
            assert json.loads(saved.config)["tag"] == "vpn0"
            assert [s.name for s in saved.services] == ["local"]
            assert [(h.id, h.address) for h in saved.hosts] == [(host_id, "saved.example")]

        await record("review")
        await review_users()
        with GetDB() as db:
            limited = db.query(User).filter_by(username="limited").one()
            assert limited.data_limit_reached and not limited.activated

        await record("reset")
        limited_before_reset = lifetime["limited"]
        # A queued update can still refer to a tag retired while disconnected.
        # The same panel writer must be able to send the subsequent quota reset.
        await client.update_user(types.SimpleNamespace(id=999, username="stale", key="unused"),
                                 {"retired-tag"})
        await reset_user_data_usage()
        with GetDB() as db:
            limited = db.query(User).filter_by(username="limited").one()
            assert limited.used_traffic == 0 and limited.is_active and limited.activated
            assert limited.lifetime_used_traffic == limited_before_reset
        await record("finish")
    finally:
        await disconnect_node(client)


if __name__ == "__main__":
    asyncio.run(exercise())
