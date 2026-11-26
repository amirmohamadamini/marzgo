"""Drive the upstream panel monitor and update queue against a disposable SQLite database."""
import asyncio
import atexit
import ctypes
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
from app import marznode
from app.db import GetDB, crud
from app.db.base import engine
from app.db.models import Backend, Inbound, InboundHost, Node, Service, User
from app.models.node import NodeStatus

assert Path(engine.url.database) == db_path
config = Config(str(panel_root / "alembic.ini"))
config.set_main_option("script_location", str(panel_root / "app/db/migrations"))
command.upgrade(config, "head")


async def wait_for_step(step):
    received = await asyncio.to_thread(input)
    assert received == step, (received, step)


async def exercise():
    with GetDB() as db:
        node = Node(name="fixture", address="127.0.0.1", port=panel_port,
                    connection_backend=transport)
        inbound = Inbound(tag="vpn0", config='{"protocol":"vless"}',
                          protocol="vless", node=node)
        host = InboundHost(inbound=inbound, remark="custom", address="saved.example")
        service = Service(name="local", inbounds=[inbound])
        for name, key in [("control", 1), ("limited", 5000)]:
            user = User(username=name, key=f"00000000-0000-0000-0000-{key:012x}",
                        data_limit=100, services=[service])
            db.add(user)
        db.add(host)
        db.commit()
        node_id, inbound_id, host_id = node.id, inbound.id, host.id
        cert = types.SimpleNamespace(key="", certificate="")
        if transport == "grpclib":
            cert.key = Path("key.pem").read_text()
            cert.certificate = Path("cert.pem").read_text()
        await marznode.operations.add_node(node, cert)

    client = marznode.nodes[node_id]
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

        await wait_for_step("revoke")
        with GetDB() as db:
            limited = db.query(User).filter_by(username="limited").one()
            limited.used_traffic = limited.data_limit
            assert limited.data_limit_reached and not limited.is_active
            marznode.operations.update_user(limited, remove=True)
            limited.activated = False
            db.commit()

        await wait_for_step("reactivate")
        with GetDB() as db:
            limited = db.query(User).filter_by(username="limited").one()
            crud.reset_user_data_usage(db, limited)
            assert limited.is_active
            marznode.operations.update_user(limited)
            limited.activated = True
            db.commit()
        await wait_for_step("finish")
    finally:
        if client._streaming_task:
            client._streaming_task.cancel()
        await marznode.operations.remove_node(node_id)
        if transport == "grpcio":
            atexit.unregister(client._close_channel)


asyncio.run(exercise())
