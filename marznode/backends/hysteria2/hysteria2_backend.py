import asyncio
from pathlib import Path
from secrets import token_hex
from typing import AsyncIterator

import aiohttp
from aiohttp import web

from marznode.backends.abstract_backend import VPNBackend
from marznode.models import Inbound, User
from marznode.storage import BaseStorage
from marznode.utils.config_file import write_config
from marznode.utils.key_gen import generate_password
from marznode.utils.network import find_free_port
from ._config import HysteriaConfig
from ._runner import Hysteria


class HysteriaBackend(VPNBackend):
    backend_type = "hysteria2"
    config_format = 2

    def __init__(self, executable_path: str, config_path: str, storage: BaseStorage):
        self._app_runner = None
        self._runner = Hysteria(executable_path)
        self._config_path = config_path
        self._storage = storage
        self._inbounds = []
        self._users = {}
        self._active_config = None
        self._stats_port = None
        self._stats_secret = None
        self._user_sync_lock = asyncio.Lock()
        self._restore_users = None

    @property
    def running(self) -> bool:
        return self._runner.running

    @property
    def version(self):
        return self._runner.version

    def contains_tag(self, tag: str) -> bool:
        return any(inbound.tag == tag for inbound in self._inbounds)

    def list_inbounds(self) -> list:
        return self._inbounds

    def get_config(self) -> str:
        return Path(self._config_path).read_text()

    def configure_user_replay(self, lock, restore_users):
        self._user_sync_lock = lock
        self._restore_users = restore_users

    async def start(self, config: str | None = None):
        async with self._user_sync_lock:
            if self.running:
                raise RuntimeError("Hysteria is already running")
            await self._replace(config)

    async def restart(self, backend_config: str | None):
        async with self._user_sync_lock:
            await self._replace(backend_config)

    async def _replace(self, override: str | None):
        candidate = HysteriaConfig(override or self.get_config())
        self._storage.validate_inbounds(self, [candidate.get_inbound()])
        previous = self._active_config
        try:
            await self._runner.stop()
            await self._launch(candidate)
            if override:
                write_config(self._config_path, override)
        except BaseException:
            if previous is None:
                await self._close()
            else:
                try:
                    await self._runner.stop()
                    await self._launch(previous)
                except BaseException:
                    await self._close()
                    raise
            raise
        self._active_config = candidate

    async def _launch(self, config: HysteriaConfig):
        self._users.clear()
        if self._app_runner is None:
            app = web.Application()
            app.router.add_post("/", self._auth_callback)
            self._app_runner = web.AppRunner(app)
            await self._app_runner.setup()
            await web.TCPSite(self._app_runner, "127.0.0.1", 0).start()
        auth_port = self._app_runner.addresses[0][1]
        self._stats_port = find_free_port()
        self._stats_secret = token_hex(16)
        runtime_config = config.render(auth_port, self._stats_port, self._stats_secret)
        await self._runner.start(runtime_config)
        await self._wait_ready()
        self._inbounds = [config.get_inbound()]
        self._storage.replace_inbounds(self, self._inbounds)
        if self._restore_users is not None:
            await self._restore_users(self)
        else:
            for user in await self._storage.list_inbound_users("hysteria2"):
                await self.add_user(user, self._inbounds[0])

    async def _wait_ready(self):
        # /online is authenticated and leaves traffic counters untouched.
        async with asyncio.timeout(30), self._stats_session(timeout=1) as session:
            while self.running:
                try:
                    async with session.get("/online") as response:
                        response.raise_for_status()
                        await response.json()
                        return
                except (aiohttp.ClientConnectionError, asyncio.TimeoutError):
                    await asyncio.sleep(0.05)
        raise RuntimeError("Hysteria exited before its stats API was ready")

    async def stop(self):
        async with self._user_sync_lock:
            await self._close()

    async def _close(self):
        try:
            await self._runner.stop()
        finally:
            if self._app_runner is not None:
                await self._app_runner.cleanup()
                self._app_runner = None
            self._users.clear()
            self._inbounds = []
            self._storage.replace_inbounds(self, [])
            self._active_config = None

    def _stats_session(self, timeout=5):
        return aiohttp.ClientSession(
            base_url=f"http://127.0.0.1:{self._stats_port}",
            headers={"Authorization": self._stats_secret},
            timeout=aiohttp.ClientTimeout(total=timeout),
        )

    async def add_user(self, user: User, inbound: Inbound) -> None:
        self._users[generate_password(user.key)] = user

    async def remove_user(self, user: User, inbound: Inbound) -> None:
        self._users.pop(generate_password(user.key), None)
        # A previous attempt may have revoked the password and lost its kick reply.
        try:
            async with self._stats_session() as session:
                async with session.post(
                    "/kick", json=[f"{user.id}.{user.username}"], allow_redirects=False,
                ) as response:
                    if not 200 <= response.status < 300:
                        raise OSError(f"Hysteria kick returned HTTP {response.status}")
        except aiohttp.ClientError as error:
            raise OSError("Hysteria kick failed") from error

    async def get_logs(self, include_buffer: bool) -> AsyncIterator:
        async with self._runner.subscribe() as stream:
            if include_buffer:
                for line in self._runner.get_buffer():
                    yield line
            async for line in stream:
                yield line

    async def get_usages(self):
        async with self._stats_session() as session:
            async with session.get("/traffic?clear=1") as response:
                response.raise_for_status()
                data = await response.json()
        usages = {}
        for identifier, usage in data.items():
            uid = int(identifier.split(".", 1)[0])
            usages[uid] = usages.get(uid, 0) + usage["tx"] + usage["rx"]
        return usages

    async def _auth_callback(self, request: web.Request):
        user = self._users.get((await request.json())["auth"])
        if user:
            return web.json_response({"ok": True, "id": f"{user.id}.{user.username}"})
        return web.Response(status=404)
