"""Check how a panel that verifies node certificates connects to the real node.

Uses the panel's own grpclib client. Needs panel_client.py from the fixtures.
"""
import asyncio
import hashlib
import os
from pathlib import Path
import ssl
import sys

os.environ.pop("NODE_TLS_CA_FILE", None)
sys.path.insert(0, os.environ["PANEL_FIXTURES_DIR"])
from panel_client import GetDB, Node, connect_node, disconnect_node, fixture_node, panel_port, running_node
from app.db import crud
from app.marznode import grpclib
from app.marznode.marznode_pb2 import Empty
from app.utils.crypto import create_secure_context, generate_certificate

binary = sys.argv[4]
CERT, KEY = Path(os.environ["SSL_CERT_FILE"]), Path(os.environ["SSL_KEY_FILE"])


def fingerprint():
    return hashlib.sha256(ssl.PEM_cert_to_DER_cert(CERT.read_text())).hexdigest()


def stored(node_id):
    with GetDB() as db:
        node = db.get(Node, node_id)
        return node.certificate_fingerprint, node.refused_fingerprint


async def until(condition):
    # The node opens its port after 13 seconds and the panel tries every ten.
    async with asyncio.timeout(45):
        while not condition():
            await asyncio.sleep(.05)


async def call(address, cert="cert.pem", key="key.pem", trusted=None):
    """Send one request over the panel's channel, without its monitor."""
    channel = grpclib.NodeChannel(address, panel_port, ssl=create_secure_context(cert, key, trusted))
    try:
        async with asyncio.timeout(5):
            reply = await grpclib.MarzServiceStub(channel).FetchBackends(Empty())
        assert [backend.name for backend in reply.backends] == ["xray"]
    finally:
        channel.close()


async def exercise():
    with GetDB() as db:
        node = fixture_node()
        db.add(node)
        db.commit()
        node_id = node.id
        client = await connect_node(node)

    async with running_node(binary):
        await until(lambda: client.synced)
        first = fingerprint()
        assert stored(node_id) == (first, None)

        # The node must refuse a client certificate it does not trust.
        stranger = generate_certificate()
        Path("stranger.pem").write_text(stranger["cert"])
        Path("stranger.key").write_text(stranger["key"])
        await call("127.0.0.1")
        try:
            await call("127.0.0.1", "stranger.pem", "stranger.key")
        except TimeoutError:
            raise
        except Exception as exc:
            print("untrusted client certificate refused:", repr(exc), flush=True)
        else:
            raise AssertionError("the node accepted an untrusted client certificate")
    await until(lambda: not client.synced)

    # Setting names later must not change the certificate that the panel knows.
    os.environ["SSL_CERT_HOSTS"] = "localhost,127.0.0.1"
    async with running_node(binary):
        await until(lambda: client.synced)
        assert fingerprint() == first and stored(node_id) == (first, None)
        print("fingerprint unchanged after a restart", flush=True)
    await until(lambda: not client.synced)

    # The documented replacement: move the certificate away and keep the key.
    key = KEY.read_bytes()
    CERT.rename("old.cert")
    async with running_node(binary):
        await until(lambda: stored(node_id)[1])
        second = fingerprint()
        assert KEY.read_bytes() == key and second != first
        assert stored(node_id) == (first, second) and not client.synced
        try:
            await client._channel.__connect__()
        except grpclib.CertificateRefused:
            print("different fingerprint refused", flush=True)
        else:
            raise AssertionError("the panel accepted a different certificate")
        with GetDB() as db:
            assert crud.accept_node_certificate(db, db.get(Node, node_id), second)
        await until(lambda: client.synced)
        assert stored(node_id) == (second, None)
        await disconnect_node(client)

        # From here on the panel verifies names, as with NODE_TLS_CA_FILE.
        grpclib.NODE_TLS_CA_FILE = str(CERT)
        with GetDB() as db:
            node = db.get(Node, node_id)
            node.address = "localhost"
            client = await connect_node(node)
        await until(lambda: client.synced)
        await disconnect_node(client)
        await call("127.0.0.1", trusted=str(CERT))
        print("matching name and address accepted", flush=True)

        # The node listens on 127.0.0.2 too, but its certificate lacks it.
        await call("127.0.0.2")
        for trusted, address in ((str(CERT), "127.0.0.2"), ("old.cert", "localhost")):
            try:
                await call(address, trusted=trusted)
            except ssl.SSLCertVerificationError as exc:
                print(f"{address} with {Path(trusted).name} refused:", exc.verify_message, flush=True)
            else:
                raise AssertionError(f"accepted {address} with {trusted}")


asyncio.run(exercise())
