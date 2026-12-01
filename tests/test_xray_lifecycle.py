import asyncio
import sys
import tempfile
import unittest
from pathlib import Path
from unittest.mock import AsyncMock, patch

from marznode.backends.xray._config import XrayConfig
from marznode.backends.xray.xray_backend import XrayBackend
from marznode.storage.memory import MemoryStorage


class XrayLifecycleTest(unittest.IsolatedAsyncioTestCase):
    def test_api_has_only_one_canonical_source_field(self):
        with self.assertRaisesRegex(ValueError, "canonical spelling api"):
            XrayConfig('{"api":{},"API":{},"inbounds":[]}')

    async def test_restarts_with_unread_logs_and_stays_down_on_explicit_stop(self):
        create_process = asyncio.create_subprocess_exec

        async def start_test_process(*args, **kwargs):
            return await create_process(
                sys.executable,
                "-u",
                "-c",
                "import sys, time\n"
                "sys.stdin.read()\n"
                "print('[Warning] core: Xray 1.2.3 started')\n"
                "print('extra log line\\n' * 200)\n"
                "time.sleep(60)\n",
                **kwargs,
            )

        with (
            tempfile.TemporaryDirectory() as directory,
            patch("marznode.backends.xray._runner.get_version", return_value="1.2.3"),
            patch("marznode.backends.xray.xray_backend.XrayAPI.get_sys_stats", new_callable=AsyncMock),
            patch(
                "marznode.backends.xray._runner.asyncio.create_subprocess_exec",
                side_effect=start_test_process,
            ),
            patch("marznode.backends.xray.xray_backend.XRAY_RESTART_ON_FAILURE", True),
            patch("marznode.backends.xray.xray_backend.XRAY_RESTART_ON_FAILURE_INTERVAL", 0),
        ):
            config = Path(directory) / "xray.json"
            config.write_text('{"inbounds": []}')
            backend = XrayBackend("xray", directory, str(config), MemoryStorage())
            restored = asyncio.Event()

            async def restore(_backend):
                restored.set()

            backend.configure_user_replay(asyncio.Lock(), restore)
            with backend._runner.get_logs_stm():
                try:
                    await asyncio.wait_for(backend.start(), timeout=2)
                    socket = Path(backend._config["api"]["listen"])
                    self.assertTrue(socket.is_absolute())
                    self.assertEqual(socket.parent.stat().st_mode & 0o777, 0o700)
                    self.assertFalse(backend._config["inbounds"])
                    process = backend._runner._process
                    process.kill()

                    await asyncio.wait_for(restored.wait(), timeout=2)
                    self.assertIsNot(backend._runner._process, process)
                    self.assertTrue(backend.running)
                    self.assertFalse(socket.parent.exists())
                    restored.clear()
                    await backend.stop()

                    with self.assertRaises(asyncio.TimeoutError):
                        await asyncio.wait_for(restored.wait(), timeout=0.1)
                    self.assertFalse(backend.running)
                finally:
                    await backend.stop()

    async def test_refuses_exited_core_without_management_api(self):
        with tempfile.TemporaryDirectory() as directory, patch(
            "marznode.backends.xray._runner.get_version", return_value="test"
        ):
            config = Path(directory) / "xray.json"
            config.write_text('{"inbounds": []}')
            executable = Path(directory) / "immediate-exit"
            executable.write_text("#!/bin/sh\ncat > /dev/null\nexit 1\n")
            executable.chmod(0o700)
            backend = XrayBackend(str(executable), directory, str(config), MemoryStorage())
            with self.assertRaisesRegex(RuntimeError, "before its management API"):
                await asyncio.wait_for(backend.start(), 2)
            self.assertFalse(backend.running)
            self.assertIsNone(backend._api)
            await backend.stop()
