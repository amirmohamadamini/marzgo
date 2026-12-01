"""What a vpn server should do"""

import asyncio
import logging
from pathlib import Path
from tempfile import TemporaryDirectory

from grpclib.exceptions import StreamTerminatedError

from marznode.backends.abstract_backend import VPNBackend
from marznode.backends.xray._config import XrayConfig
from marznode.backends.xray._runner import XrayCore
from marznode.backends.xray.api import XrayAPI
from marznode.backends.xray.api.exceptions import XConnectionError
from marznode.backends.xray.api.types.account import accounts_map
from marznode.config import XRAY_RESTART_ON_FAILURE, XRAY_RESTART_ON_FAILURE_INTERVAL
from marznode.models import User, Inbound
from marznode.storage import BaseStorage
from marznode.utils.config_file import write_config

logger = logging.getLogger(__name__)


class XrayBackend(VPNBackend):
    backend_type = "xray"
    config_format = 1

    def __init__(
        self,
        executable_path: str,
        assets_path: str,
        config_path: str,
        storage: BaseStorage,
    ):
        self._config = None
        self._inbound_tags = set()
        self._inbounds = list()
        self._api = None
        self._socket_dir = None
        self._runner = XrayCore(executable_path, assets_path)
        self._storage = storage
        self._config_path = config_path
        self._restart_lock = asyncio.Lock()
        self._user_sync_lock = asyncio.Lock()
        self._restore_users = None
        self._watcher = None

    @property
    def running(self) -> bool:
        return self._runner.running

    @property
    def version(self):
        return self._runner.version

    def contains_tag(self, tag: str) -> bool:
        return tag in self._inbound_tags

    def list_inbounds(self) -> list:
        return self._inbounds

    def get_config(self) -> str:
        with open(self._config_path) as f:
            return f.read()

    def configure_user_replay(self, lock, restore_users):
        self._user_sync_lock = lock
        self._restore_users = restore_users

    async def add_storage_users(self, retired_tags=()):
        if self._restore_users is not None:
            if retired_tags:
                await self._restore_users(self, retired_tags)
            else:
                await self._restore_users(self)

    async def _restart_on_failure(self):
        while True:
            await self._runner.stop_event.wait()
            self._runner.stop_event.clear()
            delay = max(0, XRAY_RESTART_ON_FAILURE_INTERVAL)
            while not self.running:
                await asyncio.sleep(delay)
                async with self._restart_lock, self._user_sync_lock:
                    if self.running:
                        break
                    try:
                        retired = await self.start()
                        await self.add_storage_users(retired)
                    except Exception:
                        logger.exception("Failed to recover Xray")
                        delay = min(30, max(1, 2 * delay))

    def _prepare(self, text):
        cfg = XrayConfig(text)
        inbounds = cfg.list_inbounds()
        self._storage.validate_inbounds(self, inbounds)
        return cfg, inbounds

    async def _wait_ready(self, api):
        async with asyncio.timeout(5):
            while self.running:
                try:
                    await api.get_sys_stats()
                    return
                except (OSError, StreamTerminatedError, XConnectionError):
                    await asyncio.sleep(0.05)
            raise RuntimeError("Xray exited before its management API became ready")

    async def _launch(self, cfg):
        # A fresh owner-only directory also isolates a replacement from any
        # stale socket left behind when the previous core was killed.
        socket_dir = TemporaryDirectory(prefix="marznode-")
        path = str(Path(socket_dir.name, "api.sock"))
        if "," in path:
            socket_dir.cleanup()
            raise ValueError("the temporary directory for the Xray API cannot contain a comma")
        cfg["api"]["listen"] = path
        api = XrayAPI(path=path)
        try:
            await self._runner.start(cfg)
            await self._wait_ready(api)
        except BaseException:
            api.close()
            await self._runner.stop()
            socket_dir.cleanup()
            raise
        if self._api is not None:
            self._api.close()
        if self._socket_dir is not None:
            self._socket_dir.cleanup()
        self._socket_dir = socket_dir
        self._api = api
        self._config = cfg
        logger.info("Xray %s management API ready", self.version)

    def _register(self, inbounds):
        retired = self._inbound_tags - {i.tag for i in inbounds}
        self._storage.replace_inbounds(self, inbounds)
        self._inbound_tags = {i.tag for i in inbounds}
        self._inbounds = inbounds
        return retired

    async def start(self, backend_config: str | None = None):
        if self.running:
            raise RuntimeError("Xray is already running")
        text = self.get_config() if backend_config is None else backend_config
        cfg, inbounds = self._prepare(text)
        await self._launch(cfg)
        if backend_config is not None:
            write_config(self._config_path, text)
        retired = self._register(inbounds)
        if XRAY_RESTART_ON_FAILURE and self._watcher is None:
            self._watcher = asyncio.create_task(self._restart_on_failure())
        return retired

    async def stop(self):
        if self._watcher is not None:
            self._watcher.cancel()
            await asyncio.gather(self._watcher, return_exceptions=True)
            self._watcher = None
        async with self._restart_lock, self._user_sync_lock:
            await self._runner.stop()
            if self._api is not None:
                self._api.close()
                self._api = None
            if self._socket_dir is not None:
                self._socket_dir.cleanup()
                self._socket_dir = None
            self._register([])

    async def restart(self, backend_config: str | None):
        async with self._restart_lock, self._user_sync_lock:
            old = self._config
            cfg, inbounds = self._prepare(backend_config or self.get_config())
            await self._runner.stop()
            try:
                await self._launch(cfg)
                if backend_config:
                    write_config(self._config_path, backend_config)
            except Exception:
                if old is not None:
                    await self._runner.stop()
                    await self._launch(old)
                    await self.add_storage_users()
                raise
            retired = self._register(inbounds)
            await self.add_storage_users(retired)

    async def add_user(self, user: User, inbound: Inbound):
        email = f"{user.id}.{user.username}"

        account_class = accounts_map[inbound.protocol]
        flow = inbound.config["flow"] or ""
        logger.debug(flow)
        user_account = account_class(
            email=email,
            seed=user.key,
            flow=flow,
        )

        await self._api.add_inbound_user(inbound.tag, user_account)

    async def remove_user(self, user: User, inbound: Inbound):
        email = f"{user.id}.{user.username}"
        await self._api.remove_inbound_user(inbound.tag, email)

    async def get_usages(self, reset: bool = True) -> dict[int, int]:
        async with asyncio.timeout(5):
            return await self._api.get_user_usages(reset=reset)

    async def get_logs(self, include_buffer: bool = True):
        if include_buffer:
            for line in self._runner.get_buffer():
                yield line
        log_stm = self._runner.get_logs_stm()
        async with log_stm:
            async for line in log_stm:
                yield line
