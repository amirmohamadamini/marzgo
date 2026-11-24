"""Panel RPCs for user reconciliation, backend management, and usage accounting."""

import asyncio
import json
import logging
from collections import defaultdict
from time import monotonic, process_time

from grpclib import GRPCError, Status
from grpclib.server import Stream

from marznode.backends.abstract_backend import VPNBackend
from marznode.backends.xray.xray_backend import XrayBackend
from marznode.storage import BaseStorage
from .user_sync import UserSync
from .service_grpc import MarzServiceBase
from .service_pb2 import (
    BackendConfig as BackendConfig_pb2,
    Backend,
    BackendLogsRequest,
    RestartBackendRequest,
    BackendStats,
)
from .service_pb2 import (
    UserData,
    UsersData,
    Empty,
    BackendsResponse,
    Inbound,
    UsersStats,
    LogLine,
)
from ..models import User

logger = logging.getLogger(__name__)
XRAY_SNAPSHOT_BATCH_SIZE = 32


class MarzService(MarzServiceBase):
    """Add/Update/Delete users based on calls from the client"""

    def __init__(self, storage: BaseStorage, backends: dict[str, VPNBackend]):
        self._started_at = monotonic()
        self._backends = backends
        self._storage = storage
        self._user_sync = UserSync(storage, backends)
        self._usage_lock = asyncio.Lock()
        self._pending_usage: dict[int, int] = defaultdict(int)
        self._usage_collection: asyncio.Task | None = None
        self._restarts: set[asyncio.Task] = set()

    async def close(self):
        await asyncio.gather(*self._restarts, return_exceptions=True)
        await self._user_sync.close()
        if self._usage_collection is not None:
            self._usage_collection.cancel()
            await asyncio.gather(self._usage_collection, return_exceptions=True)

    def _matches_target(self, user_data: UserData) -> bool:
        data = user_data.user
        target = self._user_sync.targets.get(data.id)
        if target is None:
            return False
        user, tags = target
        return (
            user.username == data.username
            and user.key == data.key
            and tags == [inbound.tag for inbound in user_data.inbounds]
        )

    def _set_user_target(self, user_data: UserData):
        data = user_data.user
        user = User(id=data.id, username=data.username, key=data.key)
        self._user_sync.set_target(user, [i.tag for i in user_data.inbounds])

    async def _update_user(self, user_data: UserData):
        await self._user_sync.validate_tags({i.tag for i in user_data.inbounds})
        self._set_user_target(user_data)
        await self._user_sync.reconcile(user_data.user.id)

    async def SyncUsers(self, stream: Stream[UserData, Empty]) -> None:
        async for user_data in stream:
            async with self._user_sync.lock:
                await self._update_user(user_data)
        await stream.send_message(Empty())

    async def FetchBackends(
        self,
        stream: Stream[Empty, BackendsResponse],
    ) -> None:
        await stream.recv_message()
        backends = [
            Backend(
                name=name,
                type=backend.backend_type,
                version=backend.version,
                inbounds=[
                    Inbound(tag=i.tag, config=json.dumps(i.config))
                    for i in backend.list_inbounds()
                ],
            )
            for name, backend in self._backends.items()
        ]
        await stream.send_message(BackendsResponse(backends=backends))

    async def RepopulateUsers(
        self,
        stream: Stream[UsersData, Empty],
    ) -> None:
        users_data = (await stream.recv_message()).users_data
        started = monotonic()
        cpu = process_time()
        logger.info(
            "Received user snapshot: users=%d memberships=%d service_age_s=%.3f",
            len(users_data), sum(len(item.inbounds) for item in users_data),
            started - self._started_at,
        )
        outcome = "incomplete"
        try:
            await self._repopulate_users(users_data)
            outcome = "applied"
        finally:
            logger.info(
                "User snapshot %s: elapsed_s=%.3f node_cpu_s=%.3f",
                outcome, monotonic() - started, process_time() - cpu,
            )
        await stream.send_message(Empty())

    async def _repopulate_users(self, users_data):
        async with self._user_sync.lock:
            await self._user_sync.validate_tags(
                {inbound.tag for item in users_data for inbound in item.inbounds}
            )
            stored_users = await self._storage.list_users()
            cold_xray = (
                not self._user_sync.targets
                and not stored_users
                and all(isinstance(b, XrayBackend) for b in self._backends.values())
            )
            requested = {item.user.id for item in users_data}
            for user_data in users_data:
                if stored_users and self._matches_target(user_data):
                    continue
                self._set_user_target(user_data)
            for user in stored_users:
                if user.id not in requested:
                    self._user_sync.set_target(user, [])
            # Include an unconfirmed first add, even if storage never saw it.
            for uid, (user, _) in list(self._user_sync.targets.items()):
                if uid not in requested:
                    self._user_sync.set_target(user, [])
            uids = list(self._user_sync.targets)
            if cold_xray and len(uids) > 1:
                await self._reconcile_cold_xray(uids)
                return
            first_error = None
            for uid in uids:
                error = await self._user_sync.reconcile(uid)
                if first_error is None:
                    first_error = error
            if first_error is not None:
                raise first_error

    async def _reconcile_cold_xray(self, uids: list[int]):
        first_error = None
        for start in range(0, len(uids), XRAY_SNAPSHOT_BATCH_SIZE):
            batch = [
                asyncio.create_task(self._user_sync.reconcile(uid))
                for uid in uids[start : start + XRAY_SNAPSHOT_BATCH_SIZE]
            ]
            # Drain all in-flight work before a permanent error releases the
            # lock to a newer snapshot, stream update, or core restart.
            await asyncio.gather(*batch, return_exceptions=True)
            for task in batch:
                error = task.result()
                if first_error is None:
                    first_error = error
        if first_error is not None:
            raise first_error

    async def _collect_usage(self):
        for backend in self._backends.values():
            stats = await backend.get_usages()
            for uid, usage in stats.items():
                self._pending_usage[uid] += usage

    async def FetchUsersStats(self, stream: Stream[Empty, UsersStats]) -> None:
        await stream.recv_message()
        async with self._usage_lock:
            if self._usage_collection is None:
                self._usage_collection = asyncio.create_task(self._collect_usage())
            try:
                # A backend resets its counters when it services the read. Let
                # that read finish even when the panel cancels the request.
                await asyncio.shield(self._usage_collection)
            finally:
                if self._usage_collection.done():
                    self._usage_collection = None
            response = UsersStats()
            add_sample = response.users_stats.add
            for uid, usage in self._pending_usage.items():
                add_sample(uid=uid, usage=usage)
            await stream.send_message(response)
            self._pending_usage.clear()

    def _get_backend(self, name: str) -> VPNBackend:
        if name not in self._backends:
            raise GRPCError(Status.NOT_FOUND, f"Unknown backend {name!r}")
        return self._backends[name]

    async def StreamBackendLogs(
        self, stream: Stream[BackendLogsRequest, LogLine]
    ) -> None:
        req = await stream.recv_message()
        backend = self._get_backend(req.backend_name)
        async for line in backend.get_logs(req.include_buffer):
            await stream.send_message(LogLine(line=line))

    async def FetchBackendConfig(
        self, stream: Stream[Backend, BackendConfig_pb2]
    ) -> None:
        req = await stream.recv_message()
        backend = self._get_backend(req.name)
        config = backend.get_config()
        await stream.send_message(
            BackendConfig_pb2(configuration=config, config_format=backend.config_format)
        )

    async def RestartBackend(
        self, stream: Stream[RestartBackendRequest, Empty]
    ) -> None:
        message = await stream.recv_message()

        backend = self._get_backend(message.backend_name)
        # A disconnected panel must not interrupt replacement or user replay.
        restart = asyncio.create_task(
            backend.restart(message.config.configuration or None),
            name=f"Restart {message.backend_name}",
        )
        self._restarts.add(restart)
        restart.add_done_callback(self._restart_finished)
        await asyncio.shield(restart)
        await stream.send_message(Empty())

    def _restart_finished(self, task: asyncio.Task):
        self._restarts.discard(task)
        if not task.cancelled() and (error := task.exception()) is not None:
            logger.error("%s failed", task.get_name(), exc_info=error)

    async def GetBackendStats(self, stream: Stream[Backend, BackendStats]):
        req = await stream.recv_message()
        backend = self._get_backend(req.name)
        await stream.send_message(BackendStats(running=backend.running))
