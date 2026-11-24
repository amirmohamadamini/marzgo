"""
The grpc Service to add/update/delete users
Right now it only supports Xray but that is subject to change
"""

import asyncio
import json
import logging
from collections import defaultdict

from grpclib import GRPCError, Status
from grpclib.server import Stream

from marznode.backends.abstract_backend import VPNBackend
from marznode.storage import BaseStorage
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


class MarzService(MarzServiceBase):
    """Add/Update/Delete users based on calls from the client"""

    def __init__(self, storage: BaseStorage, backends: dict[str, VPNBackend]):
        self._backends = backends
        self._storage = storage
        self._user_sync_lock = asyncio.Lock()

    def _resolve_tag(self, inbound_tag: str) -> VPNBackend:
        for backend in self._backends.values():
            if backend.contains_tag(inbound_tag):
                return backend
        raise

    async def _sync_user_inbounds(self, user: User, tags: list[str]):
        stored_user = await self._storage.list_users(user.id)
        if stored_user is not None:
            user = stored_user
        current = {inbound.tag: inbound for inbound in user.inbounds}
        desired = await self._storage.list_inbounds(tag=list(dict.fromkeys(tags)))
        desired_tags = {inbound.tag for inbound in desired}

        # Record each confirmed change so a retry resumes after the last success.
        for inbound in list(current.values()):
            if inbound.tag in desired_tags:
                continue
            backend = self._resolve_tag(inbound.tag)
            logger.debug(
                "removing user `%s` from inbound `%s`", user.username, inbound.tag
            )
            await backend.remove_user(user, inbound)
            del current[inbound.tag]
            await self._storage.update_user_inbounds(user, list(current.values()))
        for inbound in desired:
            if inbound.tag in current:
                continue
            backend = self._resolve_tag(inbound.tag)
            logger.debug("adding user `%s` to inbound `%s`", user.username, inbound.tag)
            await backend.add_user(user, inbound)
            current[inbound.tag] = inbound
            await self._storage.update_user_inbounds(user, list(current.values()))

        if not tags and stored_user is not None:
            await self._storage.remove_user(user)
        elif tags and not desired and stored_user is None:
            await self._storage.update_user_inbounds(user, [])

    async def _update_user(self, user_data: UserData):
        data = user_data.user
        user = User(id=data.id, username=data.username, key=data.key)
        await self._sync_user_inbounds(
            user, [inbound.tag for inbound in user_data.inbounds]
        )

    async def SyncUsers(self, stream: Stream[UserData, Empty]) -> None:
        async for user_data in stream:
            async with self._user_sync_lock:
                await self._update_user(user_data)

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
        async with self._user_sync_lock:
            for user_data in users_data:
                await self._update_user(user_data)
            user_ids = {user_data.user.id for user_data in users_data}
            for storage_user in await self._storage.list_users():
                if storage_user.id not in user_ids:
                    await self._sync_user_inbounds(storage_user, [])
        await stream.send_message(Empty())

    async def FetchUsersStats(self, stream: Stream[Empty, UsersStats]) -> None:
        await stream.recv_message()
        all_stats = defaultdict(int)

        for backend in self._backends.values():
            stats = await backend.get_usages()

            for user, usage in stats.items():
                all_stats[user] += usage

        logger.debug(all_stats)
        user_stats = [
            UsersStats.UserStats(uid=uid, usage=usage)
            for uid, usage in all_stats.items()
        ]
        await stream.send_message(UsersStats(users_stats=user_stats))

    async def StreamBackendLogs(
        self, stream: Stream[BackendLogsRequest, LogLine]
    ) -> None:
        req = await stream.recv_message()
        if req.backend_name not in self._backends:
            raise
        async for line in self._backends[req.backend_name].get_logs(req.include_buffer):
            await stream.send_message(LogLine(line=line))

    async def FetchBackendConfig(
        self, stream: Stream[Backend, BackendConfig_pb2]
    ) -> None:
        req = await stream.recv_message()
        backend = self._backends[req.name]
        config = backend.get_config()
        await stream.send_message(
            BackendConfig_pb2(configuration=config, config_format=backend.config_format)
        )

    async def RestartBackend(
        self, stream: Stream[RestartBackendRequest, Empty]
    ) -> None:
        message = await stream.recv_message()

        await self._backends[message.backend_name].restart(message.config.configuration)
        await stream.send_message(Empty())

    async def GetBackendStats(self, stream: Stream[Backend, BackendStats]):
        backend = await stream.recv_message()
        if backend.name not in self._backends.keys():
            raise GRPCError(
                Status.NOT_FOUND,
                "Backend doesn't exist",
            )
        running = self._backends[backend.name].running
        await stream.send_message(BackendStats(running=running))
