"""Connect through each discovered transport using the panel's Xray subscription."""
import asyncio
from copy import deepcopy
from datetime import datetime, timedelta, timezone
from http.client import HTTPConnection, HTTPException
import json
import os
from pathlib import Path
import socket
import ssl
import base64
import subprocess
import sys
import time
from uuid import uuid4

from cryptography import x509
from cryptography.hazmat.primitives import hashes, serialization
from cryptography.hazmat.primitives.asymmetric import ec, x25519
from cryptography.x509.oid import ExtendedKeyUsageOID, NameOID

from panel_client import (
    Backend, GetDB, Inbound, InboundHost, Node, NodeStatus, Service, User,
    connect_node, disconnect_node, fixture_node, running_node, transport,
)
from app.utils.share import generate_subscription

(node_binary, origin, tcp_port, ws_port, wss_port, vmess_port, trojan_port,
 ss_port, reality_port, shipped_port, proxy_port) = sys.argv[4:]
server_name = "vpn.example.test"


def generate_certificates():
    def name(value):
        return x509.Name([x509.NameAttribute(NameOID.COMMON_NAME, value)])

    def certificate(subject, issuer, key):
        now = datetime.now(timezone.utc)
        return (x509.CertificateBuilder().subject_name(subject).issuer_name(issuer)
                .public_key(key.public_key()).serial_number(x509.random_serial_number())
                .not_valid_before(now - timedelta(minutes=1)).not_valid_after(now + timedelta(days=1)))

    ca = name("Marzgo fixture CA")
    ca_key = ec.generate_private_key(ec.SECP256R1())
    root = (certificate(ca, ca, ca_key)
            .add_extension(x509.BasicConstraints(ca=True, path_length=0), critical=True)
            .sign(ca_key, hashes.SHA256()))
    key = ec.generate_private_key(ec.SECP256R1())
    leaf = (certificate(name(server_name), ca, key)
            .add_extension(x509.SubjectAlternativeName([x509.DNSName(server_name)]), critical=False)
            .add_extension(x509.ExtendedKeyUsage([ExtendedKeyUsageOID.SERVER_AUTH]), critical=False)
            .sign(ca_key, hashes.SHA256()))
    pem = serialization.Encoding.PEM
    Path("ca.pem").write_bytes(root.public_bytes(pem))
    Path("leaf.pem").write_bytes(leaf.public_bytes(pem))
    Path("leaf-key.pem").write_bytes(key.private_bytes(
        pem, serialization.PrivateFormat.PKCS8, serialization.NoEncryption()))


def inbound(tag, port, network, tls, protocol="vless"):
    stream = {"network": network, "security": "tls" if tls else "none"}
    if network == "ws":
        stream["wsSettings"] = {"path": f"/transport/{tag}", "host": "ws.edge.test"}
    if network == "grpc":
        stream["grpcSettings"] = {"serviceName": "fixture.rpc"}
    if tls:
        certificate = Path("leaf.pem")
        key = Path("leaf-key.pem")
        if network == "ws":
            # Omitted ALPN must select HTTP/1.1 for the panel's WebSocket client.
            stream["tlsSettings"] = {"certificates": [{
                "certificate": certificate.read_text().splitlines(),
                "key": key.read_text().splitlines(),
            }]}
        else:
            stream["tlsSettings"] = {"certificates": [{
                "certificateFile": str(certificate.resolve()), "keyFile": str(key.resolve()),
            }]}
    return {
        "tag": tag, "listen": "127.0.0.1", "port": int(port), "protocol": protocol,
        "settings": {"clients": [], **({"decryption": "none"} if protocol == "vless" else {})}, "streamSettings": stream,
    }


def fetch_origin():
    path = f"/{uuid4()}"
    conn = HTTPConnection("127.0.0.1", int(proxy_port), timeout=8)
    try:
        conn.request("GET", f"http://{origin}{path}", headers={"Connection": "close"})
        response = conn.getresponse()
        return response.status == 200 and response.read() == path.encode()
    except (HTTPException, OSError):
        return False
    finally:
        conn.close()


def request(outbound):
    # Carry the panel's outbound into a loopback-only client. The stock
    # template's routing rules would send the private test origin direct.
    config = {
        "log": {"loglevel": "info"},
        "inbounds": [{"protocol": "http", "listen": "127.0.0.1", "port": int(proxy_port)}],
        "outbounds": [outbound],
    }
    Path("proxy.json").write_text(json.dumps(config))
    with open("proxy.log", "w+") as log, subprocess.Popen(
        [os.environ["XRAY_EXECUTABLE_PATH"], "run", "-c", "proxy.json"], stdout=log,
        stderr=subprocess.STDOUT,
    ) as proc:
        try:
            deadline = time.monotonic() + 5
            while True:
                try:
                    with socket.create_connection(("127.0.0.1", int(proxy_port)), timeout=.2):
                        break
                except OSError:
                    if proc.poll() is not None or time.monotonic() >= deadline:
                        raise AssertionError(Path("proxy.log").read_text())
                    time.sleep(.02)
            success = fetch_origin()
        finally:
            if proc.poll() is None:
                proc.terminate()
            try:
                proc.wait(timeout=5)
            except subprocess.TimeoutExpired:
                proc.kill()
                raise
        log.seek(0)
        return success, log.read()


def check_subscription(outbound):
    stream = outbound.get("streamSettings") or {}
    if stream.get("network") == "ws":
        assert stream["wsSettings"]["host"] == "ws.edge.test", stream
    if stream.get("network") == "grpc":
        assert stream["grpcSettings"]["serviceName"] == "fixture.rpc", stream
    if stream.get("security") == "tls":
        tls = stream["tlsSettings"]
        assert tls["allowInsecure"] is False and tls["serverName"] == server_name
        assert tls["alpn"] == ["h2", "http/1.1"], tls
        tls["disableSystemRoot"] = True
        tls["certificates"] = [{"usage": "verify", "certificateFile": str(Path("ca.pem").resolve())}]
        wrong_name = deepcopy(outbound)
        wrong_name["streamSettings"]["tlsSettings"]["serverName"] = "wrong.example.test"
        ok, log = request(wrong_name)
        assert not ok and "x509:" in log and "wrong.example.test" in log, log

    ok, log = request(outbound)
    assert ok, log
    wrong_user = deepcopy(outbound)
    if outbound["protocol"] in {"vless", "vmess"}:
        wrong_user["settings"]["vnext"][0]["users"][0]["id"] = str(uuid4())
    else:
        wrong_user["settings"]["servers"][0]["password"] = uuid4().hex
    ok, log = request(wrong_user)
    assert not ok, log


async def exercise(target_port):
    def b64(key):
        return base64.urlsafe_b64encode(key).rstrip(b"=").decode()

    key = x25519.X25519PrivateKey.generate()
    reality = inbound("reality", reality_port, "tcp", False)
    reality["streamSettings"].update(security="reality", realitySettings={
        "target": f"127.0.0.1:{target_port}", "serverNames": [server_name],
        "privateKey": b64(key.private_bytes_raw()), "shortIds": ["0123456789abcdef"],
    })
    shipped_path = Path(__file__).resolve().parents[1] / "xray_config.json"
    shipped = json.loads(shipped_path.read_text())["inbounds"][0]
    shipped.update(listen="127.0.0.1", port=int(shipped_port))
    inbounds = [
        inbound("tcp-tls", tcp_port, "tcp", True),
        inbound("ws", ws_port, "ws", False),
        inbound("ws-tls", wss_port, "ws", True),
        inbound("vmess", vmess_port, "grpc", False, "vmess"),
        inbound("trojan", trojan_port, "tcp", True, "trojan"),
        inbound("shadowsocks", ss_port, "tcp", False, "shadowsocks"),
        reality, shipped,
    ]
    Path("xray.json").write_text(json.dumps({
        "inbounds": inbounds,
        "outbounds": [{"protocol": "freedom", "settings": {"finalRules": [
            {"action": "allow", "port": origin.split(":")[1]},
        ]}}],
    }))
    with GetDB() as db:
        node = fixture_node()
        service = Service(name="transport-fixture")
        user = User(username="transportuser", key=uuid4().hex, services=[service])
        hosts = {}
        for item in inbounds:
            row = Inbound(node=node, tag=item["tag"], protocol=item["protocol"], config="{}")
            service.inbounds.append(row)
            hosts[row.tag] = InboundHost(
                inbound=row, remark=row.tag, address="127.0.0.1", sni=server_name,
            )
        db.add_all([user, *hosts.values()])
        db.commit()
        identities = {tag: (host.id, host.inbound_id) for tag, host in hosts.items()}
        node_id, user_id, service_id = node.id, user.id, service.id
        client = await connect_node(node)
    try:
        async with running_node(node_binary) as proc:
            async with asyncio.timeout(45):
                while not client.synced:
                    assert proc.returncode is None, f"standalone node exited with {proc.returncode}"
                    await asyncio.sleep(.05)
            with GetDB() as db:
                assert db.get(Node, node_id).status == NodeStatus.healthy
                assert db.query(Backend.name, Backend.backend_type).one() == ("xray", "xray")
                assert db.query(Inbound).count() == len(inbounds)
                for item in inbounds:
                    tag = item["tag"]
                    host_id, inbound_id = identities[tag]
                    row = db.get(Inbound, inbound_id)
                    assert (row.tag, row.service_ids, [h.id for h in row.hosts]) == (
                        tag, [service_id], [host_id])
                    stream = item["streamSettings"]
                    is_ws = stream["network"] == "ws"
                    expected = {
                        "tag": tag, "port": item["port"], "protocol": item["protocol"],
                        "network": None if tag == "shadowsocks" else stream["network"],
                        "tls": stream["security"],
                        "sni": [], "host": ["ws.edge.test"] if is_ws else [], "flow": None,
                        "path": f"/transport/{tag}" if is_ws else None,
                        "header_type": None, "is_fallback": False,
                    }
                    if stream["network"] == "grpc":
                        expected["path"] = "fixture.rpc"
                    if tag == shipped["tag"]:
                        expected["header_type"] = "http"
                    if tag == "reality":
                        expected.update(flow="xtls-rprx-vision", fp="chrome", sni=[server_name],
                                        pbk=b64(key.public_key().public_bytes_raw()), sid="0123456789abcdef")
                    assert json.loads(row.config) == expected, row.config
                configs = json.loads(generate_subscription(db.get(User, user_id), "xray"))
            assert sorted(c["remarks"] for c in configs) == sorted(identities)
            for config in configs:
                await asyncio.to_thread(check_subscription, config["outbounds"][0])
                print(f"{transport}: {config['remarks']} subscription reached fresh origin", flush=True)
    finally:
        await disconnect_node(client)


async def main():
    # REALITY forwards its initial handshake to a TLS 1.3 destination. Keep
    # this dependency inside the fixture, on a kernel-assigned loopback port.
    generate_certificates()
    tls = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    tls.minimum_version = ssl.TLSVersion.TLSv1_3
    tls.set_alpn_protocols(["h2", "http/1.1"])
    tls.load_cert_chain("leaf.pem", "leaf-key.pem")
    async with await asyncio.start_server(lambda _, w: w.close(), "127.0.0.1", 0, ssl=tls) as target:
        await exercise(target.sockets[0].getsockname()[1])


asyncio.run(main())
