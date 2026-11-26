import socket
from uuid import UUID, uuid4


def probe(origin, inbound, key):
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
