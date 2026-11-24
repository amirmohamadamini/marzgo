import asyncio
from pathlib import Path
import sys
import tempfile
import unittest
from unittest.mock import patch

import aiohttp
from aiohttp import web

from marznode.backends.hysteria2 import hysteria2_backend
from marznode.backends.hysteria2._runner import Hysteria
from marznode.models import User
from marznode.service.user_sync import UserSync
from marznode.storage import MemoryStorage
from marznode.utils.key_gen import generate_password


class StatsServer:
    """Stand in for the child process on its actual loopback HTTP interface."""

    def __init__(self):
        self.running = False
        self.kicks = []
        self.kick_status = 200
        self.server = None

    async def start(self, config):
        if config["listen"] == "invalid":
            return
        self.auth_url = config["auth"]["http"]["url"]
        self.secret = config["trafficStats"]["secret"]
        app = web.Application()
        app.router.add_post("/kick", self.kick)
        app.router.add_get("/online", self.online)
        self.server = web.AppRunner(app)
        await self.server.setup()
        port = int(config["trafficStats"]["listen"].split(":")[1])
        await web.TCPSite(self.server, "127.0.0.1", port).start()
        self.running = True

    async def online(self, request):
        if request.headers.get("Authorization") != self.secret:
            raise web.HTTPUnauthorized()
        return web.json_response({})

    async def kick(self, request):
        if request.headers.get("Authorization") != self.secret:
            raise web.HTTPUnauthorized()
        self.kicks.append(await request.json())
        return web.Response(status=self.kick_status)

    async def stop(self):
        if self.server is not None:
            await self.server.cleanup()
            self.server = None
        self.running = False


class HysteriaLifecycleTest(unittest.IsolatedAsyncioTestCase):
    async def asyncSetUp(self):
        directory = self.enterContext(tempfile.TemporaryDirectory())
        self.path = Path(directory, "config.yaml")
        self.original = "# keep this formatting\nlisten: :443\n"
        self.path.write_text(self.original)
        self.core = StatsServer()
        self.storage = MemoryStorage()
        with patch.object(hysteria2_backend, "Hysteria", return_value=self.core):
            self.backend = hysteria2_backend.HysteriaBackend("", str(self.path), self.storage)
        await self.backend.start()
        self.addAsyncCleanup(self.backend.stop)
        self.sync = UserSync(self.storage, {"hysteria2": self.backend})
        self.sync.RETRY_INITIAL_DELAY = 0.01
        self.addAsyncCleanup(self.sync.close)
        self.user = User(id=7, username="test", key="demo")
        self.client = await self.enterAsyncContext(aiohttp.ClientSession())

    async def update(self, enabled):
        async with self.sync.lock:
            self.sync.set_target(self.user, ["hysteria2"] if enabled else [])
            return await self.sync.reconcile(self.user.id)

    async def auth_status(self):
        async with self.client.post(self.core.auth_url, json={"auth": generate_password(self.user.key)}) as response:
            return response.status

    async def test_restart_replays_then_revoke_retries_kick_without_password(self):
        await self.update(True)
        await self.backend.restart("")
        self.assertEqual(self.original, self.path.read_text())
        self.assertEqual(200, await self.auth_status())
        await self.backend.restart("listen: :8443\n")
        self.assertEqual("listen: :8443\n", self.path.read_text())
        self.assertEqual(200, await self.auth_status())
        self.core.kick_status = 503
        self.assertIsInstance(await self.update(False), OSError)
        self.assertEqual(404, await self.auth_status())
        self.core.kick_status = 200
        async with asyncio.timeout(2):
            while await self.storage.list_users(7) is not None:
                await asyncio.sleep(0.01)
        self.assertEqual([["7.test"]] * len(self.core.kicks), self.core.kicks)
        self.assertGreaterEqual(len(self.core.kicks), 2)
        await self.backend.restart(None)
        self.assertEqual(404, await self.auth_status())

    async def test_invalid_and_unstartable_configs_preserve_working_service(self):
        await self.update(True)
        with self.assertRaises(ValueError):
            await self.backend.restart("[")
        with self.assertRaises(RuntimeError):
            await self.backend.restart("listen: invalid")
        self.assertEqual(self.original, self.path.read_text())
        self.assertEqual(443, self.backend.list_inbounds()[0].config["port"])
        self.assertEqual(200, await self.auth_status())

    async def test_failed_save_restores_active_config_and_memberships(self):
        await self.update(True)
        with patch.object(hysteria2_backend, "write_config", side_effect=OSError("disk full")):
            with self.assertRaises(OSError):
                await self.backend.restart("listen: :8443")
        self.assertEqual(self.original, self.path.read_text())
        self.assertEqual(443, self.backend.list_inbounds()[0].config["port"])
        self.assertEqual(200, await self.auth_status())

    async def test_restart_waits_for_pending_revoke_and_replays_latest_targets(self):
        await self.update(True)
        self.core.kick_status = 503
        async with self.sync.lock:
            restart = asyncio.create_task(self.backend.restart(""))
            await asyncio.sleep(0)
            self.assertFalse(restart.done())
            self.sync.set_target(self.user, [])
            self.assertIsInstance(await self.sync.reconcile(7), OSError)
        await restart
        self.assertEqual(404, await self.auth_status())
        self.assertIsNone(await self.storage.list_users(7))

    async def test_reenable_after_failed_kick_reinstalls_password(self):
        await self.update(True)
        self.core.kick_status = 503
        await self.update(False)
        self.assertEqual(404, await self.auth_status())
        await self.update(True)
        self.assertEqual(200, await self.auth_status())


class RunnerTest(unittest.IsolatedAsyncioTestCase):
    async def test_stalled_subscriber_does_not_block_log_capture_or_yaml_cleanup(self):
        directory = Path(self.enterContext(tempfile.TemporaryDirectory()))
        exe = directory / "core with spaces"
        exe.write_text(
            f"#!{sys.executable}\nimport pathlib, sys\n"
            "if 'version' in sys.argv:\n    print('Version: v2.0.0')\n"
            "else:\n    print(sys.argv[-1])\n"
            "    assert pathlib.Path(sys.argv[-1]).is_file()\n"
            "    for idx in range(1200): print(str(idx) + 'x' * 1000)\n"
        )
        exe.chmod(0o700)
        runner = Hysteria(str(exe))
        async with runner.subscribe() as stream:
            await runner.start({})
            await asyncio.wait_for(runner._capture_task, timeout=3)
            yaml_path = Path((await stream.receive()).decode().strip())
            self.assertFalse(yaml_path.exists())
            self.assertEqual(len(runner.get_buffer()), 100)
            self.assertTrue(runner.get_buffer()[-2].startswith(b"1199"))
            self.assertEqual(runner.get_buffer()[-1], b"")
        self.assertFalse(runner._snd_streams)
        await runner.stop()

    async def test_spawn_failure_removes_yaml(self):
        directory = Path(self.enterContext(tempfile.TemporaryDirectory()))
        with patch("marznode.backends.hysteria2._runner.get_version", return_value="2"):
            runner = Hysteria(str(directory / "missing"))
        with patch("tempfile.tempdir", str(directory)), self.assertRaises(FileNotFoundError):
            await runner.start({})
        self.assertEqual(list(directory.iterdir()), [])
