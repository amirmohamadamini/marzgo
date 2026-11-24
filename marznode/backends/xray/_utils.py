"""xray utilities"""

import re
import subprocess
from typing import Dict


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


def get_x25519(xray_path: str, private_key: str = None) -> Dict[str, str] | None:
    """
    get x25519 public key using the private key
    :param xray_path:
    :param private_key:
    :return: x25519 publickey
    """
    cmd = [xray_path, "x25519"]
    if private_key:
        cmd.extend(["-i", private_key])
    output = subprocess.check_output(cmd, stderr=subprocess.STDOUT).decode("utf-8")
    fields = dict(
        line.split(": ", 1) for line in output.splitlines() if ": " in line
    )
    private = fields.get("PrivateKey") or fields.get("Private key")
    public = (
        fields.get("Password (PublicKey)") or fields.get("Password")
        or fields.get("PublicKey") or fields.get("Public key")
    )
    if private and public:
        return {"private_key": private, "public_key": public}
    raise ValueError("Unrecognized key labels in Xray x25519 output")
