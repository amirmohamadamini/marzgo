import unittest
from unittest.mock import AsyncMock, MagicMock

from marznode.backends.xray.api.exceptions import EmailExistsError, EmailNotFoundError
from marznode.backends.xray.xray_backend import XrayBackend
from marznode.models import Inbound, User
from marznode.service import service_pb2
from marznode.service.service import MarzService
from marznode.storage.memory import MemoryStorage


class XrayMembership:
    def __init__(self):
        self.tags = set()
        self.calls_until_failure = 0

    def check_connection(self):
        if self.calls_until_failure:
            self.calls_until_failure -= 1
            if self.calls_until_failure == 0:
                raise ConnectionRefusedError("Xray API unavailable")

    async def add_inbound_user(self, tag, account):
        self.check_connection()
        if tag in self.tags:
            raise EmailExistsError("User already exists", account.email)
        self.tags.add(tag)

    async def remove_inbound_user(self, tag, email):
        self.check_connection()
        if tag not in self.tags:
            raise EmailNotFoundError("User not found", email)
        self.tags.remove(tag)


class UserSyncTest(unittest.IsolatedAsyncioTestCase):
    def setUp(self):
        self.user = User(id=1, username="tester", key="test-key")
        self.storage = MemoryStorage()
        self.api = XrayMembership()
        self.inbounds = {
            tag: Inbound(tag=tag, protocol="vless", config={"flow": ""})
            for tag in ("first", "second")
        }
        for inbound in self.inbounds.values():
            self.storage.register_inbound(inbound)

        # Exercise XrayBackend's user methods without launching Xray.
        self.backend = XrayBackend.__new__(XrayBackend)
        self.backend._api = self.api
        self.backend._inbound_tags = set(self.inbounds)
        self.service = MarzService(self.storage, {"xray": self.backend})

    async def sync(self, *tags):
        stream = MagicMock()
        stream.__aiter__.return_value = [
            service_pb2.UserData(
                user=service_pb2.User(
                    id=self.user.id, username=self.user.username, key=self.user.key
                ),
                inbounds=[service_pb2.Inbound(tag=tag) for tag in tags],
            )
        ]
        await self.service.SyncUsers(stream)

    async def assert_membership(self, *tags):
        stored = await self.storage.list_users(self.user.id)
        self.assertEqual(self.api.tags, set(tags))
        if tags:
            self.assertIsNotNone(stored)
            self.assertEqual({inbound.tag for inbound in stored.inbounds}, set(tags))
        else:
            self.assertIsNone(stored)

    async def test_xray_preserves_transport_errors(self):
        error = ConnectionRefusedError("Xray API unavailable")
        inbound = self.inbounds["first"]
        self.backend._api = MagicMock(
            add_inbound_user=AsyncMock(side_effect=error),
            remove_inbound_user=AsyncMock(side_effect=error),
        )
        for operation in (self.backend.add_user, self.backend.remove_user):
            with self.subTest(operation=operation.__name__):
                with self.assertRaises(ConnectionRefusedError) as raised:
                    await operation(self.user, inbound)
                self.assertIs(raised.exception, error)

    async def test_sync_retries_partial_add(self):
        self.api.calls_until_failure = 2
        with self.assertRaises(ConnectionRefusedError):
            await self.sync("first", "second")
        self.assertEqual(len(self.api.tags), 1)
        await self.assert_membership(*self.api.tags)

        await self.sync("first", "second")
        await self.assert_membership("first", "second")

    async def test_repopulate_retries_partial_removal(self):
        await self.sync("first", "second")
        self.api.calls_until_failure = 2
        stream = MagicMock(
            recv_message=AsyncMock(return_value=service_pb2.UsersData()),
            send_message=AsyncMock(),
        )
        with self.assertRaises(ConnectionRefusedError):
            await self.service.RepopulateUsers(stream)
        stream.send_message.assert_not_awaited()
        self.assertEqual(len(self.api.tags), 1)
        await self.assert_membership(*self.api.tags)

        await self.service.RepopulateUsers(stream)
        stream.send_message.assert_awaited_once()
        await self.assert_membership()
