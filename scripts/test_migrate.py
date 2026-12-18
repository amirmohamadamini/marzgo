"""Exercise the migration phases without Docker, root, or live node data."""

import builtins
import json
from pathlib import Path
import runpy
import shutil
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch


SCRIPT = Path(__file__).with_name("migrate")
OLD = "python-node"
OLD_ID = "a" * 64
IMAGE = "sha256:" + "b" * 64
NEW_ID = "c" * 64
RESTART = "on-failure:5"


class MigrationTests(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        root = Path(temp.name)
        self.old_data = root / "old-data"
        self.old_data.mkdir()
        self.config = self.old_data / "xray_config.json"
        self.config.write_text('{"inbounds":[{"tag":"ws"}]}\n')
        self.client = self.old_data / "client.pem"
        self.client.write_text("test public certificate\n")
        self.app = root / "app"
        self.data = root / "data"
        self.backups = root / "backups"
        self.backups.mkdir()
        self.info = {
            "Id": OLD_ID,
            "Name": "/" + OLD,
            "Image": IMAGE,
            "Config": {"Image": "dawsh/marznode:latest", "WorkingDir": "/app",
                       "Env": ["INSECURE=true", "SERVICE_ADDRESS=127.0.0.1",
                               "SERVICE_PORT=5566", "XRAY_VLESS_REALITY_FLOW=",
                               "XRAY_CONFIG_PATH=/var/lib/marznode/xray_config.json"]},
            "HostConfig": {"NetworkMode": "host", "RestartPolicy": {
                "Name": "on-failure", "MaximumRetryCount": 5}},
            "Mounts": [{"Source": str(self.old_data), "Type": "bind",
                        "Destination": "/var/lib/marznode"}],
            "State": {"Running": True},
        }
        self.calls = []
        self.fail_check = False
        self.fail_up = False
        with patch.object(sys, "path", [str(SCRIPT.parent), *sys.path]):
            self.migrate = runpy.run_path(str(SCRIPT), run_name="test")["migrate"]
        self.addCleanup(patch.stopall)
        patch.dict(
            self.migrate.__globals__,
            APP=self.app,
            DATA=self.data,
            BACKUPS=self.backups,
            docker=self.docker,
        ).start()
        patch("os.chown").start()
        patch("time.sleep").start()

    def docker(self, *args):
        args = tuple(str(arg) for arg in args)
        self.calls.append(args)
        if args[0] == "inspect":
            if args[-1] == NEW_ID:
                return json.dumps([{"State": {"Running": True}, "RestartCount": 0}])
            return json.dumps([self.info])
        if args[0] == "cp":
            source = args[-2].split(":", 1)[1]
            shutil.copyfile(self.old_data / Path(source).name, args[-1])
        if args[:2] == ("image", "save"):
            option = "-o" if "-o" in args else "--output"
            Path(args[args.index(option) + 1]).write_bytes(b"mock image")
        if args[0] == "compose":
            if "ps" in args and "-q" in args:
                return NEW_ID
            if "-check" in args and self.fail_check:
                raise subprocess.CalledProcessError(1, args)
            if "up" in args and self.fail_up:
                raise subprocess.CalledProcessError(1, args)
        return ""

    def run_migration(self, reply="SWITCH"):
        with patch.object(builtins, "input", return_value=reply) as confirmation:
            try:
                result = self.migrate(OLD)
            except (subprocess.CalledProcessError, ValueError, RuntimeError, SystemExit) as exc:
                result = exc
        return result, confirmation

    def command_index(self, *tokens):
        return next(i for i, args in enumerate(self.calls) if all(token in args for token in tokens))

    def assert_old_untouched(self):
        for args in self.calls:
            if args[0] in {"update", "stop", "start", "rm", "rename"}:
                self.fail(f"Unexpected old-node mutation: {args}")
            if args[0] == "compose" and "up" in args:
                self.fail(f"Unexpected Go service startup: {args}")
        self.assertEqual(self.config.read_text(), '{"inbounds":[{"tag":"ws"}]}\n')

    def test_tls_and_settings(self):
        self.info["Config"]["Env"].remove("INSECURE=true")
        self.info["Config"]["Env"].extend([
            "INSECURE=false", "SSL_CLIENT_CERT_FILE=/var/lib/marznode/client.pem",
            "SSL_CERT_FILE=./server.cert", "SSL_KEY_FILE=./server.key"])
        for name in ("server.cert", "server.key"):
            (self.old_data / name).write_text("fixture")
        self.assertIsNone(self.run_migration()[0])
        env = (self.app / ".env").read_text().splitlines()
        for setting in ("SERVICE_PORT=5566", "SERVICE_ADDRESS=127.0.0.1",
                        "XRAY_VLESS_REALITY_FLOW=", "INSECURE=false"):
            self.assertIn(setting, env)
        self.command_index("cp", OLD_ID + ":/app/server.key")
        self.assertEqual((self.data / "server.key").stat().st_mode & 0o777, 0o600)

    def test_extra_backend_rejected_before_backup(self):
        self.info["Config"]["Env"].append("SING_BOX_ENABLED=yes")
        result, confirmation = self.run_migration()
        self.assertIsInstance(result, ValueError)
        confirmation.assert_not_called()
        self.assertFalse(self.app.exists())
        self.assert_old_untouched()

    def test_preflight_failure_keeps_python_running(self):
        self.fail_check = True
        result, confirmation = self.run_migration()
        self.assertIsInstance(result, subprocess.CalledProcessError)
        self.command_index("compose", "-check")
        confirmation.assert_not_called()
        self.assert_old_untouched()

    def test_cancel_keeps_python_running(self):
        result, confirmation = self.run_migration("cancel")
        self.assertNotIsInstance(result, BaseException)
        confirmation.assert_called_once()
        self.command_index("compose", "-check")
        self.assert_old_untouched()

    def test_switch_preflights_before_stopping_old_node(self):
        result, confirmation = self.run_migration()
        self.assertNotIsInstance(result, BaseException)
        confirmation.assert_called_once()
        check = self.command_index("compose", "-check")
        disable_restart = self.command_index("update", "--restart=no")
        stop = self.command_index("stop", OLD_ID)
        up = self.command_index("compose", "up")
        self.assertLess(check, disable_restart)
        self.assertLess(disable_restart, stop)
        self.assertLess(stop, up)
        self.assertEqual((self.data / "xray_config.json").read_bytes(), self.config.read_bytes())
        self.assertEqual(self.config.read_text(), '{"inbounds":[{"tag":"ws"}]}\n')
        self.assertFalse(any(args[0] in {"start", "rm"} for args in self.calls))

    def test_startup_failure_removes_go_container_and_restores_python(self):
        self.fail_up = True
        result, _ = self.run_migration()
        self.assertIsInstance(result, subprocess.CalledProcessError)
        up = self.command_index("compose", "up")
        remove = self.command_index("compose", "rm")
        start = self.command_index("start", OLD_ID)
        restore_restart = self.command_index("update", f"--restart={RESTART}")
        self.assertLess(up, remove)
        self.assertLess(remove, restore_restart)
        self.assertLess(restore_restart, start)
        self.assertEqual(self.config.read_text(), '{"inbounds":[{"tag":"ws"}]}\n')

    def test_explicit_rollback_after_successful_switch(self):
        result, _ = self.run_migration()
        self.assertNotIsInstance(result, BaseException)
        state = self.app / "rollback.json"
        self.assertEqual(json.loads(state.read_text()), [OLD_ID, RESTART])
        self.calls.clear()
        self.migrate.__globals__["rollback"]()
        remove = self.command_index("compose", "rm")
        restore_restart = self.command_index("update", f"--restart={RESTART}")
        start = self.command_index("start", OLD_ID)
        self.assertLess(remove, restore_restart)
        self.assertLess(restore_restart, start)
        self.assertFalse(state.exists())
        self.assertTrue((self.app / "rolled-back.json").exists())
        self.assertEqual((self.data / "xray_config.json").read_bytes(), self.config.read_bytes())

    def test_existing_destination_is_untouched(self):
        for destination in (self.app, self.data):
            with self.subTest(destination=destination):
                destination.mkdir()
                sentinel = destination / "sentinel"
                sentinel.write_text("existing deployment\n")
                result, confirmation = self.run_migration()
                self.assertIsInstance(result, ValueError)
                confirmation.assert_not_called()
                self.assert_old_untouched()
                self.assertEqual(sentinel.read_text(), "existing deployment\n")
                shutil.rmtree(destination)


if __name__ == "__main__":
    unittest.main()
