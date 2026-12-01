import base64
import os
import stat
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

from marznode.backends.xray._utils import reality_public_key
from marznode.utils.ssl import create_secure_context, generate_keypair


class PrivateKeysTest(unittest.TestCase):
    def test_reality_public_key_matches_rfc7748_vector(self):
        def encode(hex_value):
            return base64.urlsafe_b64encode(bytes.fromhex(hex_value)).decode().rstrip("=")

        secret = encode("77076d0a7318a57d3c16c17251b26645df4c2f87ebc0992ab177fba51db92c2a")
        public = encode("8520f0098930a754748b7ddcb43ef75a0dbf3a0d26381af4eba4a98eaa9b4e6a")
        with patch("subprocess.Popen", side_effect=AssertionError):
            self.assertEqual(reality_public_key(secret), public)
            for value in (None, "", secret[:-1], secret + "=", "+" * 43):
                with self.assertRaisesRegex(ValueError, "^Invalid REALITY private key$"):
                    reality_public_key(value)

    def test_generated_and_existing_management_key_modes(self):
        with tempfile.TemporaryDirectory() as directory:
            key = Path(directory) / "key"
            cert = Path(directory) / "cert"
            previous = os.umask(0)
            try:
                generate_keypair(key, cert)
            finally:
                os.umask(previous)
            self.assertEqual(stat.S_IMODE(key.stat().st_mode), 0o600)
            create_secure_context(cert, key, trusted=cert)
            key.chmod(0o644)
            with self.assertRaisesRegex(PermissionError, "0600"):
                create_secure_context(cert, key, trusted=cert)

    def test_incomplete_identity_is_preserved(self):
        with tempfile.TemporaryDirectory() as directory:
            key = Path(directory) / "key"
            cert = Path(directory) / "cert"
            for survivor in [key, cert]:
                survivor.write_bytes(b"existing")
                with self.assertRaises(FileExistsError):
                    generate_keypair(key, cert)
                self.assertEqual(survivor.read_bytes(), b"existing")
                survivor.unlink()
