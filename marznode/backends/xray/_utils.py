"""xray utilities"""

import base64
import re
import subprocess
from cryptography.hazmat.primitives.asymmetric.x25519 import X25519PrivateKey


def get_version(xray_path: str) -> str | None:
    """
    get xray version by running its executable
    :param xray_path:
    :return: xray version
    """
    cmd = [xray_path, "version"]
    output = subprocess.check_output(cmd, stderr=subprocess.STDOUT).decode()
    match = re.match(r"^Xray (\d+\.\d+\.\d+)", output)
    if match:
        return match.group(1)
    return None


def reality_public_key(private_key: str) -> str:
    """Derive the unpadded Xray public key without passing secrets to a child."""
    if not isinstance(private_key, str) or not re.fullmatch(r"[A-Za-z0-9_-]{43}", private_key):
        raise ValueError("Invalid REALITY private key")
    secret = base64.urlsafe_b64decode(private_key + "=")
    public = X25519PrivateKey.from_private_bytes(secret).public_key().public_bytes_raw()
    return base64.urlsafe_b64encode(public).decode("ascii").rstrip("=")
