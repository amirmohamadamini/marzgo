"""utilities for ssl key generation and context creation"""

import os
import ssl
import stat

from datetime import datetime, timedelta, timezone

from cryptography import x509
from cryptography.hazmat.primitives import hashes, serialization
from cryptography.hazmat.primitives.asymmetric import rsa


def generate_random_certificate() -> tuple[str, str]:
    key = rsa.generate_private_key(public_exponent=65537, key_size=4096)
    subject = x509.Name([])
    now = datetime.now(timezone.utc)
    cert = (
        x509.CertificateBuilder()
        .subject_name(subject)
        .issuer_name(subject)
        .public_key(key.public_key())
        .serial_number(x509.random_serial_number())
        .not_valid_before(now)
        .not_valid_after(now + timedelta(days=3650))
        .sign(key, hashes.SHA512())
    )
    key_pem = key.private_bytes(
        serialization.Encoding.PEM, serialization.PrivateFormat.PKCS8,
        serialization.NoEncryption(),
    ).decode("ascii")
    cert_pem = cert.public_bytes(serialization.Encoding.PEM).decode("ascii")
    return key_pem, cert_pem


def generate_keypair(key_path: str, cert_path: str) -> None:
    """
    generate a keypair and write it to files
    :param key_path:
    :param cert_path:
    :return: nothing
    """
    if os.path.lexists(key_path) or os.path.lexists(cert_path):
        raise FileExistsError("Incomplete management identity: restore the matching certificate and key")
    key, cert = generate_random_certificate()

    with open(key_path, "x", encoding="utf-8", opener=lambda path, flags: os.open(path, flags, 0o600)) as file:
        file.write(key)

    with open(cert_path, "x", encoding="utf-8") as file:
        file.write(cert)


def create_secure_context(
    server_cert: str, server_key: str, *, trusted: str
) -> ssl.SSLContext:
    """
    creates a context in which the client is verified by the certificate specified as trusted
    :param server_cert: path to server certificate
    :param server_key: path to server private key
    :param trusted: path to client certificate
    :return: a ssl context
    """
    if stat.S_IMODE(os.stat(server_key).st_mode) & 0o077:
        raise PermissionError("Management private key permits group or other access; set mode 0600")
    ctx = ssl.create_default_context(
        ssl.Purpose.CLIENT_AUTH,
        cafile=trusted,
    )
    ctx.verify_mode = ssl.CERT_REQUIRED
    ctx.load_cert_chain(server_cert, server_key)
    ctx.set_ciphers("ECDHE+AESGCM:ECDHE+CHACHA20:DHE+AESGCM:DHE+CHACHA20")
    ctx.set_alpn_protocols(["h2"])
    return ctx
