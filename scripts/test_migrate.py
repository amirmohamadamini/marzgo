"""Exercise the migration phases without Docker, root, or live node data."""

import builtins
import json
import os
from pathlib import Path
import runpy
import shutil
import signal
import stat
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
NEW_IMAGE = "sha256:" + "d" * 64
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
        self.fail_remove = False
        self.fail_pause = False
        self.restarts = 0
        self.new_image = NEW_IMAGE
        self.new_mount = self.data
        self.addCleanup(patch.stopall)
        self.confirmation = patch.object(builtins, "input", return_value="SWITCH").start()
        with patch.object(sys, "path", [str(SCRIPT.parent), *sys.path]):
            self.migrate = runpy.run_path(str(SCRIPT), run_name="test")["migrate"]
        patch.dict(
            self.migrate.__globals__,
            APP=self.app,
            DATA=self.data,
            BACKUPS=self.backups,
            docker=self.docker,
        ).start()
        patch("os.chown").start()
        patch("time.sleep").start()
        self.connect = patch("socket.create_connection").start()

    def docker(self, *args):
        args = tuple(str(arg) for arg in args)
        self.calls.append(args)
        if args[0] == "inspect":
            if args[-1] == NEW_ID:
                return json.dumps([{"State": {"Running": True}, "RestartCount": self.restarts,
                                    "Image": NEW_IMAGE, "Mounts": [{"Source": str(self.new_mount),
                                                                      "Destination": "/var/lib/marznode"}]}])
            return json.dumps([self.info])
        if args[0] == "pause" and self.fail_pause:
            raise subprocess.CalledProcessError(1, args)
        if args[0] == "cp":
            source = args[-2].split(":", 1)[1]
            shutil.copyfile(self.old_data / Path(source).name, args[-1])
        if args[:2] == ("image", "inspect"):
            return self.new_image
        if args[:2] == ("image", "save"):
            Path(args[args.index("-o") + 1]).write_bytes(b"mock image")
        if args[0] == "compose":
            if "ps" in args and "-q" in args:
                return NEW_ID
            if "-check" in args and self.fail_check:
                raise subprocess.CalledProcessError(1, args)
            if "up" in args and self.fail_up:
                raise subprocess.CalledProcessError(1, args)
        if args[:2] == ("rm", NEW_ID) and self.fail_remove:
            raise subprocess.CalledProcessError(1, args)
        return ""

    def command_index(self, *tokens):
        return next(i for i, args in enumerate(self.calls) if all(token in args for token in tokens))

    def assert_old_untouched(self):
        for args in self.calls:
            if args[0] in {"update", "stop", "start", "rm", "rename"}:
                self.fail(f"Unexpected old-node mutation: {args}")
            if args[0] == "compose" and "up" in args:
                self.fail(f"Unexpected Go service startup: {args}")
        self.assertEqual(self.config.read_text(), '{"inbounds":[{"tag":"ws"}]}\n')

    def test_detect_single_node_without_prompt(self):
        rows = "111 unrelated other/marznode:latest\n222 python dawsh/marznode:latest"
        with patch.dict(self.migrate.__globals__, docker=lambda *args: rows):
            self.assertEqual(self.migrate.__globals__["choose_node"](), "222")
        self.confirmation.assert_not_called()

    def test_multiple_nodes_require_valid_selection(self):
        rows = "111 first dawsh/marznode\n222 second docker.io/dawsh/marznode:v1"
        choose = self.migrate.__globals__["choose_node"]
        with patch.dict(choose.__globals__, docker=lambda *args: rows):
            self.confirmation.side_effect = ["2", "0", ""]
            self.assertEqual(choose(), "222")
            with self.assertRaises(ValueError):
                choose()
            with self.assertRaises(SystemExit):
                choose()

    def test_no_matching_node_stops_without_prompt(self):
        choose = self.migrate.__globals__["choose_node"]
        with patch.dict(choose.__globals__, docker=lambda *args: "111 go amiramini/marzgo"):
            with self.assertRaisesRegex(ValueError, "No running"):
                choose()
        self.confirmation.assert_not_called()

    def test_tls_and_settings(self):
        self.info["Config"]["Env"].remove("INSECURE=true")
        self.info["Config"]["Env"].extend([
            "INSECURE=false", "SSL_CLIENT_CERT_FILE=/var/lib/marznode/client.pem",
            "SSL_CERT_FILE=./server.cert", "SSL_KEY_FILE=./server.key"])
        for name in ("server.cert", "server.key"):
            (self.old_data / name).write_text("fixture")
        self.migrate(OLD)
        env = (self.app / ".env").read_text().splitlines()
        for setting in ("SERVICE_PORT=5566", "SERVICE_ADDRESS=127.0.0.1",
                        "XRAY_VLESS_REALITY_FLOW=", "INSECURE=false"):
            self.assertIn(setting, env)
        self.command_index("cp", OLD_ID + ":/app/server.key")
        self.assertEqual((self.data / "server.key").stat().st_mode & 0o777, 0o600)

    def test_extra_backend_rejected_before_backup(self):
        self.info["Config"]["Env"].append("SING_BOX_ENABLED=yes")
        with self.assertRaises(ValueError):
            self.migrate(OLD)
        self.confirmation.assert_not_called()
        self.assertFalse(self.app.exists())
        self.assert_old_untouched()

    def test_preflight_failure_keeps_python_running(self):
        self.fail_check = True
        with self.assertRaises(subprocess.CalledProcessError):
            self.migrate(OLD)
        self.command_index("compose", "-check")
        self.confirmation.assert_not_called()
        self.assert_stage_cleaned()
        self.assert_old_untouched()

    def test_cancel_keeps_python_running(self):
        self.confirmation.return_value = "cancel"
        self.migrate(OLD)
        self.confirmation.assert_called_once()
        self.assert_stage_cleaned()
        self.command_index("compose", "-check")
        self.assert_old_untouched()

    def test_switch_preflights_before_stopping_old_node(self):
        self.migrate(OLD)
        self.confirmation.assert_called_once()
        check = self.command_index("compose", "-check")
        disable_restart = self.command_index("update", "--restart=no")
        stop = self.command_index("stop", OLD_ID)
        up = self.command_index("compose", "up", "--pull", "never")
        self.assertLess(check, disable_restart)
        self.assertLess(disable_restart, stop)
        self.assertLess(stop, up)
        self.assertEqual((self.data / "xray_config.json").read_bytes(), self.config.read_bytes())
        self.assertEqual(self.config.read_text(), '{"inbounds":[{"tag":"ws"}]}\n')
        self.assertFalse(any(args[0] in {"start", "rm"} for args in self.calls))

    def test_startup_failure_removes_go_container_and_restores_python(self):
        self.fail_up = True
        with self.assertRaises(subprocess.CalledProcessError):
            self.migrate(OLD)
        up = self.command_index("compose", "up")
        remove = self.command_index("rm", NEW_ID)
        start = self.command_index("start", OLD_ID)
        restore_restart = self.command_index("update", f"--restart={RESTART}")
        self.assertLess(up, remove)
        self.assertLess(remove, restore_restart)
        self.assertLess(restore_restart, start)
        self.assertEqual(self.config.read_text(), '{"inbounds":[{"tag":"ws"}]}\n')

    def assert_stage_cleaned(self):
        self.assertFalse(self.app.exists())
        self.assertFalse(self.data.exists())
        self.assertEqual(len(list(self.backups.glob("*/python-image.tar"))), 1)

    def test_image_changes_during_confirmation(self):
        def change_image(prompt):
            self.new_image = "sha256:" + "e" * 64
            return "SWITCH"

        self.confirmation.side_effect = change_image
        with self.assertRaises(ValueError):
            self.migrate(OLD)
        self.assert_old_untouched()
        self.assert_stage_cleaned()

    def test_live_config_edit_aborts_before_stop(self):
        def edit_config(prompt):
            self.config.write_text('{"inbounds":[{"tag":"another"}]}')
            return "SWITCH"

        self.confirmation.side_effect = edit_config
        with self.assertRaisesRegex(ValueError, "changed during staging"):
            self.migrate(OLD)
        self.assertFalse(any(args[0] in {"stop", "update"} for args in self.calls))
        self.assertIn("another", self.config.read_text())
        self.assert_stage_cleaned()

    def test_python_exit_keeps_rollback_available(self):
        self.migrate(OLD)
        self.info["State"]["Running"] = False
        with self.assertRaisesRegex(ValueError, "Python node exited"):
            self.migrate.__globals__["rollback"]()
        self.assertTrue((self.app / "rollback.json").exists())

    def test_listener_failure_triggers_rollback(self):
        self.connect.side_effect = OSError("connection refused")
        with self.assertRaises((OSError, ValueError)):
            self.migrate(OLD)
        self.command_index("start", OLD_ID)
        self.assertTrue((self.app / "rolled-back.json").exists())

    def test_restart_after_up_triggers_rollback(self):
        self.restarts = 1
        with self.assertRaises(ValueError):
            self.migrate(OLD)
        self.assertLess(self.command_index("compose", "up"), self.command_index("rm", NEW_ID))
        self.command_index("start", OLD_ID)
        self.assertTrue((self.app / "rolled-back.json").exists())

    def run_with_hangup(self, command, action):
        """Run action in a child that gets SIGHUP right after a docker command."""
        calls = self.app.parent / "calls.json"

        def docker(*args):
            result = self.docker(*args)
            if args[0] == command:
                os.kill(os.getpid(), signal.SIGHUP)
            return result

        child = os.fork()
        if not child:
            status = 1
            try:
                signal.signal(signal.SIGHUP, signal.SIG_DFL)
                self.migrate.__globals__["docker"] = docker
                action()
                calls.write_text(json.dumps(self.calls))
                status = 0
            finally:
                os._exit(status)
        status = os.waitpid(child, 0)[1]
        self.assertFalse(os.WIFSIGNALED(status), f"SIGHUP killed the script after docker {command}")
        self.assertEqual(status, 0)
        self.calls = json.loads(calls.read_text())

    # A dropped SSH session sends SIGHUP to the script.
    def test_hangup_during_stop_completes_switch(self):
        self.run_with_hangup("stop", lambda: self.migrate(OLD))
        self.assertLess(self.command_index("stop", OLD_ID), self.command_index("compose", "up"))

    def test_hangup_during_rollback_restores_python(self):
        self.migrate(OLD)
        self.calls.clear()
        self.run_with_hangup("rm", self.migrate.__globals__["rollback"])
        self.assertLess(self.command_index("rm", NEW_ID), self.command_index("start", OLD_ID))

    def test_rollback_survives_closed_terminal(self):
        self.fail_up = True
        with patch.object(sys.stderr, "write", side_effect=OSError("closed terminal")):
            with self.assertRaises((OSError, subprocess.CalledProcessError)):
                self.migrate(OLD)
        self.command_index("start", OLD_ID)
        self.assertTrue((self.app / "rolled-back.json").exists())

    def record_copy(self, action=lambda: None):
        """Record the copy of the live data among the docker commands."""
        copytree = shutil.copytree

        def copy(source, *args, **kwargs):
            if Path(source) == self.old_data:
                self.calls.append(("copytree",))
                action()
            return copytree(source, *args, **kwargs)

        patch.object(shutil, "copytree", copy).start()

    def assert_paused_only_for_copy(self):
        order = [args for args in self.calls if args[0] in ("pause", "copytree", "unpause")]
        self.assertEqual(order, [("pause", OLD_ID), ("copytree",), ("unpause", OLD_ID)])

    def test_node_is_paused_only_while_its_data_is_copied(self):
        self.record_copy()
        self.migrate(OLD)
        self.assert_paused_only_for_copy()
        self.assertEqual((self.data / "xray_config.json").read_bytes(), self.config.read_bytes())

    def test_failed_copy_unpauses_node(self):
        def fail():
            raise OSError("disk full")

        self.record_copy(fail)
        with self.assertRaisesRegex(OSError, "disk full"):
            self.migrate(OLD)
        self.assert_paused_only_for_copy()
        self.assert_stage_cleaned()
        self.assert_old_untouched()

    def test_interrupted_copy_unpauses_node(self):
        self.record_copy(lambda: os.kill(os.getpid(), number))
        for number in (signal.SIGINT, signal.SIGQUIT, signal.SIGTERM):
            with self.subTest(signal=number):
                self.calls.clear()
                handler = signal.getsignal(number)
                with self.assertRaises(KeyboardInterrupt):
                    self.migrate(OLD)
                self.assert_paused_only_for_copy()
                self.assertFalse(self.app.exists() or self.data.exists())
                self.assert_old_untouched()
                self.assertEqual(signal.getsignal(number), handler)

    def test_interrupt_while_pausing_or_unpausing_node(self):
        for command in ("pause", "unpause"):
            with self.subTest(command=command):
                self.calls.clear()

                def docker(*args):
                    result = self.docker(*args)
                    if args[0] == command:
                        os.kill(os.getpid(), signal.SIGINT)
                    return result

                with patch.dict(self.migrate.__globals__, docker=docker):
                    with self.assertRaises(KeyboardInterrupt):
                        self.migrate(OLD)
                self.assertLess(self.command_index("pause"), self.command_index("unpause"))
                self.assert_old_untouched()

    @unittest.skipIf(os.geteuid(), "creating a device file requires root")
    def test_device_file_in_data_is_not_read(self):
        os.mknod(self.old_data / "disk", 0o600 | stat.S_IFCHR, os.makedev(1, 3))  # /dev/null
        with self.assertRaisesRegex(ValueError, "special file"):
            self.migrate(OLD)
        self.assertLess(self.command_index("pause"), self.command_index("unpause"))
        self.assert_stage_cleaned()
        self.assert_old_untouched()

    def test_failed_pause_leaves_node_alone(self):
        self.fail_pause = True
        self.record_copy()
        with self.assertRaises(subprocess.CalledProcessError):
            self.migrate(OLD)
        self.assertFalse(any(args[0] in ("copytree", "unpause") for args in self.calls))
        self.assert_stage_cleaned()

    def test_hangup_while_paused_unpauses_node(self):
        self.run_with_hangup("pause", lambda: self.migrate(OLD))
        self.assertLess(self.command_index("pause"), self.command_index("unpause"))

    def test_symlink_rejected_before_switch(self):
        (self.old_data / "proxy.key").symlink_to(self.client)
        with self.assertRaises(ValueError):
            self.migrate(OLD)
        self.confirmation.assert_not_called()
        self.assert_stage_cleaned()
        self.assert_old_untouched()

    def test_failed_rollback_retains_state_and_can_be_retried(self):
        self.migrate(OLD)
        self.calls.clear()
        self.fail_remove = True
        rollback = self.migrate.__globals__["rollback"]
        with self.assertRaises(subprocess.CalledProcessError):
            rollback()
        self.assertFalse(any(args[0] in {"update", "start"} for args in self.calls))
        state = self.app / "rollback.json"
        self.assertEqual(json.loads(state.read_text()), [OLD_ID, RESTART])
        for name in ("migrate", "migration_source.py"):
            self.assertEqual((self.app / "scripts" / name).read_bytes(),
                             (SCRIPT.parent / name).read_bytes())
        self.fail_remove = False
        rollback()
        self.assertFalse(state.exists())
        self.assertTrue((self.app / "rolled-back.json").exists())

    def test_rollback_rejects_foreign_container(self):
        self.migrate(OLD)
        self.calls.clear()
        self.new_mount = self.old_data
        with self.assertRaises(ValueError):
            self.migrate.__globals__["rollback"]()
        self.assert_old_untouched()
        self.assertTrue((self.app / "rollback.json").exists())

    def test_explicit_rollback_after_successful_switch(self):
        self.migrate(OLD)
        state = self.app / "rollback.json"
        self.assertEqual(json.loads(state.read_text()), [OLD_ID, RESTART])
        self.calls.clear()
        self.migrate.__globals__["rollback"]()
        remove = self.command_index("rm", NEW_ID)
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
                with self.assertRaises(ValueError):
                    self.migrate(OLD)
                self.confirmation.assert_not_called()
                self.assert_old_untouched()
                self.assertEqual(sentinel.read_text(), "existing deployment\n")
                shutil.rmtree(destination)


if __name__ == "__main__":
    unittest.main()
