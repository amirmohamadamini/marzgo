import unittest
from unittest.mock import AsyncMock, MagicMock

from marznode.backends.xray.api.exceptions import EmailExistsError, EmailNotFoundError
from marznode.backends.xray.xray_backend import XrayBackend
from marznode.models import Inbound, User
from marznode.service import service_pb2
from marznode.service.service import MarzService
from marznode.storage.memory import MemoryStorage
from marznode.utils.key_gen import generate_uuid


UPDATED_KEY = "00000000-0000-0000-0000-000000000002"


class XrayMembership:
    def __init__(self):
        self.users = {}
        self.calls_until_failure = 0
        self.lose_next_reply = False

    @property
    def tags(self):
        return {tag for tag, _ in self.users}

    def check_connection(self):
        if self.calls_until_failure:
            self.calls_until_failure -= 1
            if self.calls_until_failure == 0:
                raise ConnectionRefusedError("Xray API unavailable")

    def reply(self):
        if self.lose_next_reply:
            self.lose_next_reply = False
            raise ConnectionResetError("Xray API reply lost")

    async def add_inbound_user(self, tag, account):
        self.check_connection()
        membership = (tag, account.email)
        if membership in self.users:
            raise EmailExistsError("User already exists", account.email)
        self.users[membership] = account.id
        self.reply()

    async def remove_inbound_user(self, tag, email):
        self.check_connection()
        membership = (tag, email)
        if membership not in self.users:
            raise EmailNotFoundError("User not found", email)
        del self.users[membership]
        self.reply()


class UserSyncTest(unittest.IsolatedAsyncioTestCase):
    def setUp(self):
        self.user = User(
            id=1, username="tester", key="00000000-0000-0000-0000-000000000001"
        )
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

    def user_data(self, *tags, user=None):
        if user is None:
            user = self.user
        return service_pb2.UserData(
            user=service_pb2.User(id=user.id, username=user.username, key=user.key),
            inbounds=[service_pb2.Inbound(tag=tag) for tag in tags],
        )

    async def sync(self, *tags, user=None):
        stream = MagicMock()
        stream.__aiter__.return_value = [self.user_data(*tags, user=user)]
        await self.service.SyncUsers(stream)

    def snapshot(self, *users):
        return MagicMock(
            recv_message=AsyncMock(return_value=service_pb2.UsersData(users_data=users)),
            send_message=AsyncMock(),
        )

    async def assert_membership(self, *tags):
        stored = await self.storage.list_users(self.user.id)
        self.assertEqual(self.api.tags, set(tags))
        if tags:
            self.assertIsNotNone(stored)
            self.assertEqual({inbound.tag for inbound in stored.inbounds}, set(tags))
        else:
            self.assertIsNone(stored)

    async def assert_credentials(self, user):
        stored = await self.storage.list_users(user.id)
        self.assertIsNotNone(stored)
        self.assertEqual((stored.username, stored.key), (user.username, user.key))
        self.assertEqual([inbound.tag for inbound in stored.inbounds], ["first"])
        self.assertEqual(
            self.api.users,
            {("first", f"{user.id}.{user.username}"): generate_uuid(user.key)},
        )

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
        stream = self.snapshot()
        with self.assertRaises(ConnectionRefusedError):
            await self.service.RepopulateUsers(stream)
        stream.send_message.assert_not_awaited()
        self.assertEqual(len(self.api.tags), 1)
        await self.assert_membership(*self.api.tags)

        await self.service.RepopulateUsers(stream)
        stream.send_message.assert_awaited_once()
        await self.assert_membership()

    async def test_sync_removes_user_after_lost_add_reply(self):
        self.api.lose_next_reply = True
        with self.assertRaises(ConnectionResetError):
            await self.sync("first")
        self.assertEqual(self.api.tags, {"first"})

        await self.sync()
        await self.assert_membership()

    async def test_repopulate_removes_omitted_user_after_lost_add_reply(self):
        self.api.lose_next_reply = True
        with self.assertRaises(ConnectionResetError):
            await self.sync("first")
        self.assertEqual(self.api.tags, {"first"})

        stream = self.snapshot()
        await self.service.RepopulateUsers(stream)
        stream.send_message.assert_awaited_once()
        await self.assert_membership()

    async def test_sync_restores_user_after_lost_remove_reply(self):
        await self.sync("first")
        self.api.lose_next_reply = True
        with self.assertRaises(ConnectionResetError):
            await self.sync()
        self.assertEqual(self.api.tags, set())

        await self.sync("first")
        await self.assert_membership("first")

    async def test_repopulate_retries_snapshot_after_lost_add_reply(self):
        stream = self.snapshot(self.user_data("first", "second"))
        self.api.lose_next_reply = True
        with self.assertRaises(ConnectionResetError):
            await self.service.RepopulateUsers(stream)
        stream.send_message.assert_not_awaited()
        self.assertEqual(self.api.tags, {"first"})

        await self.service.RepopulateUsers(stream)
        stream.send_message.assert_awaited_once()
        await self.assert_membership("first", "second")

    async def test_repopulate_retries_snapshot_after_lost_remove_reply(self):
        await self.sync("first")
        stream = self.snapshot()
        self.api.lose_next_reply = True
        with self.assertRaises(ConnectionResetError):
            await self.service.RepopulateUsers(stream)
        stream.send_message.assert_not_awaited()
        self.assertEqual(self.api.tags, set())

        await self.service.RepopulateUsers(stream)
        stream.send_message.assert_awaited_once()
        await self.assert_membership()

    async def test_sync_updates_stored_credentials(self):
        await self.sync("first")
        updated = User(id=self.user.id, username=self.user.username, key=UPDATED_KEY)
        await self.sync("first", user=updated)
        await self.assert_credentials(updated)

        renamed = User(id=updated.id, username="renamed", key=updated.key)
        await self.sync("first", user=renamed)
        await self.assert_credentials(renamed)

    async def test_sync_updates_key_after_lost_add_reply(self):
        self.api.lose_next_reply = True
        with self.assertRaises(ConnectionResetError):
            await self.sync("first")
        self.assertEqual(self.api.tags, {"first"})
        updated = User(id=self.user.id, username=self.user.username, key=UPDATED_KEY)

        await self.sync("first", user=updated)

        await self.assert_credentials(updated)

    async def test_sync_renames_user_after_lost_add_reply(self):
        self.api.lose_next_reply = True
        with self.assertRaises(ConnectionResetError):
            await self.sync("first")
        self.assertEqual(self.api.tags, {"first"})
        updated = User(id=self.user.id, username="renamed", key=UPDATED_KEY)

        await self.sync("first", user=updated)

        await self.assert_credentials(updated)

    async def test_sync_does_not_confirm_an_initial_duplicate(self):
        email = f"{self.user.id}.{self.user.username}"
        self.api.users["first", email] = generate_uuid(UPDATED_KEY)

        with self.assertRaises(EmailExistsError):
            await self.sync("first")

        self.assertIsNone(await self.storage.list_users(self.user.id))
        self.assertEqual(self.api.users["first", email], generate_uuid(UPDATED_KEY))

    async def test_sync_replaces_stale_credential_after_uncertain_add(self):
        email = f"{self.user.id}.{self.user.username}"
        stale_credential = generate_uuid(UPDATED_KEY)
        self.api.users["first", email] = stale_credential
        self.api.calls_until_failure = 1
        with self.assertRaises(ConnectionRefusedError):
            await self.sync("first")
        self.assertEqual(self.api.users["first", email], stale_credential)

        await self.sync("first")

        await self.assert_credentials(self.user)

    async def test_sync_rejects_duplicate_reply_for_another_email(self):
        self.api.lose_next_reply = True
        with self.assertRaises(ConnectionResetError):
            await self.sync("first")
        error = EmailExistsError("User already exists", "2.other")
        self.api.add_inbound_user = AsyncMock(side_effect=error)

        with self.assertRaises(EmailExistsError) as raised:
            await self.sync("first")
        self.assertIs(raised.exception, error)

    async def test_sync_rejects_missing_reply_for_another_email(self):
        await self.sync("first")
        self.api.lose_next_reply = True
        with self.assertRaises(ConnectionResetError):
            await self.sync()
        error = EmailNotFoundError("User not found", "2.other")
        self.api.remove_inbound_user = AsyncMock(side_effect=error)

        with self.assertRaises(EmailNotFoundError) as raised:
            await self.sync()
        self.assertIs(raised.exception, error)

    async def test_identical_snapshot_recovers_failed_xray_restart_restore(self):
        other = User(
            id=2, username="other", key="00000000-0000-0000-0000-000000000003"
        )
        stream = self.snapshot(
            self.user_data("first"), self.user_data("first", user=other)
        )
        await self.service.RepopulateUsers(stream)
        expected_users = self.api.users.copy()

        # The replacement Xray process starts with no dynamic users.
        self.api.users.clear()
        self.backend._storage = self.storage
        self.backend._inbounds = list(self.inbounds.values())
        self.api.calls_until_failure = 1
        with self.assertLogs("marznode.service.user_sync", level="WARNING"):
            await self.backend.add_storage_users()
        self.assertEqual(set(self.api.users), {("first", "2.other")})

        await self.service.RepopulateUsers(stream)

        self.assertEqual(stream.send_message.await_count, 2)
        self.assertEqual(self.api.users, expected_users)
