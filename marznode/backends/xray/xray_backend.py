"""What a vpn server should do"""

import asyncio
import json
import logging
from collections import defaultdict

from marznode.backends.abstract_backend import VPNBackend
from marznode.backends.xray._config import XrayConfig
from marznode.backends.xray._runner import XrayCore
from marznode.backends.xray.api import XrayAPI
from marznode.backends.xray.api.types.account import accounts_map
from marznode.config import XRAY_RESTART_ON_FAILURE, XRAY_RESTART_ON_FAILURE_INTERVAL
from marznode.models import User, Inbound
from marznode.storage import BaseStorage
from marznode.utils.network import find_free_port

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
        self._runner = XrayCore(executable_path, assets_path)
        self._storage = storage
        self._config_path = config_path
        self._restart_lock = asyncio.Lock()
        self._user_sync_lock = asyncio.Lock()
        self._restore_users = None
        asyncio.create_task(self._restart_on_failure())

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

    def save_config(self, config: str) -> None:
        with open(self._config_path, "w") as f:
            f.write(config)

    def configure_user_replay(self, lock, restore_users):
        self._user_sync_lock = lock
        self._restore_users = restore_users

    async def add_storage_users(self):
        if self._restore_users is not None:
            await self._restore_users(self)

    async def _restart_on_failure(self):
        while True:
            await self._runner.stop_event.wait()
            self._runner.stop_event.clear()
            if XRAY_RESTART_ON_FAILURE:
                await asyncio.sleep(XRAY_RESTART_ON_FAILURE_INTERVAL)
                async with self._restart_lock, self._user_sync_lock:
                    # A planned restart may already have replaced the dead core.
                    if not self.running:
                        logger.warning("Restarting Xray after unexpected stop")
                        await self.start()
                        await self.add_storage_users()

    async def start(self, backend_config: str | None = None):
        if backend_config is None:
            with open(self._config_path) as f:
                backend_config = f.read()
        else:
            self.save_config(json.dumps(json.loads(backend_config), indent=2))
        xray_api_port = find_free_port()
        self._config = XrayConfig(backend_config, api_port=xray_api_port)
        new_tags = {i["tag"] for i in self._config.inbounds}
        for tag in self._inbound_tags - new_tags:
            self._storage.remove_inbound(tag)
        self._config.register_inbounds(self._storage)
        self._inbound_tags = new_tags
        self._inbounds = list(self._config.list_inbounds())
        self._api = XrayAPI("127.0.0.1", xray_api_port)
        await self._runner.start(self._config)

    async def stop(self):
        await self._runner.stop()
        for tag in self._inbound_tags:
            self._storage.remove_inbound(tag)
        self._inbound_tags = set()
        self._inbounds = set()

    async def restart(self, backend_config: str | None) -> list[Inbound] | None:
        async with self._restart_lock, self._user_sync_lock:
            if not backend_config:
                await self._runner.restart(self._config)
            else:
                await self._runner.stop()
                await self.start(backend_config)
            await self.add_storage_users()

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
        try:
            api_stats = await self._api.get_users_stats(reset=reset)
        except OSError:
            api_stats = []
        stats = defaultdict(int)
        for stat in api_stats:
            uid = int(stat.name.split(".")[0])
            stats[uid] += stat.value
        return stats

    async def get_logs(self, include_buffer: bool = True):
        if include_buffer:
            for line in self._runner.get_buffer():
                yield line
        log_stm = self._runner.get_logs_stm()
        async with log_stm:
            async for line in log_stm:
                yield line
