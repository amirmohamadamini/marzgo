"""Exercise a running Compose service with its panel RPC and a real Xray client."""
import asyncio
from http.client import HTTPConnection
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import os
from pathlib import Path
import socket
import ssl
import subprocess
import sys
import threading
import time
from uuid import uuid4

from grpclib.client import Channel
from marznode.service.service_grpc import MarzServiceStub
from marznode.service.service_pb2 import Empty, Inbound, User, UserData, UsersData
from marznode.utils.key_gen import generate_uuid

data = Path(os.environ["MARZGO_DATA_DIR"])
user = User(id=17, username="image-smoke", key=uuid4().hex)


async def register():
    tls = ssl.create_default_context(cafile=data / "server.cert")
    tls.load_cert_chain(data / "client.pem", Path(os.environ["RUNNER_TEMP"]) / "panel.key")
    tls.set_alpn_protocols(["h2"])
    async with asyncio.timeout(50):
        while True:
            async with Channel("127.0.0.1", int(os.environ["SERVICE_PORT"]), ssl=tls) as channel:
                api = MarzServiceStub(channel)
                try:
                    result = await api.FetchBackends(Empty(), timeout=3)
                except ConnectionRefusedError:
                    await asyncio.sleep(.5)
                    continue
                assert len(result.backends) == 1 and result.backends[0].name == "xray", result
                assert [i.tag for i in result.backends[0].inbounds] == ["vmess HTTP", "ws"], result
                await api.RepopulateUsers(UsersData(users_data=[
                    UserData(user=user, inbounds=[Inbound(tag="ws")]),
                ]), timeout=5)
                return


class Origin(BaseHTTPRequestHandler):
    def do_GET(self):
        self.send_response(200)
        self.end_headers()
        self.wfile.write(self.path.encode())


def proxy_request(client_command):
    with socket.socket() as reserved:
        reserved.bind(("127.0.0.1", 0))
        proxy_port = reserved.getsockname()[1]
    server_port = next(i["port"] for i in json.loads((data / "xray_config.json").read_text())["inbounds"]
                       if i["tag"] == "ws")
    config = {
        "inbounds": [{"listen": "127.0.0.1", "port": proxy_port, "protocol": "http"}],
        "outbounds": [{"protocol": "vless", "settings": {"vnext": [{
            "address": "127.0.0.1", "port": server_port,
            "users": [{"id": str(generate_uuid(user.key)), "encryption": "none"}],
        }]}, "streamSettings": {
            "network": "ws", "wsSettings": {"path": "/vpn"}, "security": "tls",
            "tlsSettings": {"serverName": "localhost", "alpn": ["http/1.1"],
                            "disableSystemRoot": True, "certificates": [{
                                "usage": "verify", "certificate": (data / "proxy.pem").read_text().splitlines(),
                            }]},
        }}],
    }
    (data / "probe.json").write_text(json.dumps(config))
    with ThreadingHTTPServer(("127.0.0.1", 25983), Origin) as origin, subprocess.Popen(client_command) as client:
        threading.Thread(target=origin.serve_forever, daemon=True).start()
        try:
            deadline = time.monotonic() + 8
            while True:
                try:
                    conn = HTTPConnection("127.0.0.1", proxy_port, timeout=5)
                    conn.connect()
                    break
                except ConnectionRefusedError:
                    if client.poll() is not None or time.monotonic() >= deadline:
                        raise
                    time.sleep(.05)
            try:
                path = "/" + uuid4().hex
                conn.request("GET", f"http://127.0.0.1:{origin.server_port}{path}", headers={"Connection": "close"})
                response = conn.getresponse()
                assert response.status == 200 and response.read() == path.encode()
            finally:
                conn.close()
        finally:
            client.terminate()
            origin.shutdown()


if __name__ == "__main__":
    asyncio.run(register())
    proxy_request(sys.argv[1:])
