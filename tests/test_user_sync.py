import asyncio
import unittest
from unittest.mock import AsyncMock, MagicMock

from marznode.backends.xray.api.exceptions import EmailExistsError, EmailNotFoundError
from marznode.backends.xray.xray_backend import XrayBackend
from marznode.models import Inbound, User
from marznode.service import service_pb2
from marznode.service.service import MarzService, XRAY_SNAPSHOT_BATCH_SIZE
from marznode.storage.memory import MemoryStorage
from marznode.utils.key_gen import generate_uuid


UPDATED_KEY = "00000000-0000-0000-0000-000000000002"


class XrayMembership:
    def __init__(self):
        self.users = {}
        self.calls_until_failure = 0
        self.lose_next_reply = False
        self.unavailable_tags = set()

    @property
    def tags(self):
        return {tag for tag, _ in self.users}

    def check_connection(self, tag):
        if tag in self.unavailable_tags:
            raise ConnectionRefusedError("Xray API unavailable")
        if self.calls_until_failure:
            self.calls_until_failure -= 1
            if self.calls_until_failure == 0:
                raise ConnectionRefusedError("Xray API unavailable")

    def reply(self):
        if self.lose_next_reply:
            self.lose_next_reply = False
            raise ConnectionResetError("Xray API reply lost")

    async def add_inbound_user(self, tag, account):
        self.check_connection(tag)
        membership = (tag, account.email)
        if membership in self.users:
            raise EmailExistsError("User already exists", account.email)
        self.users[membership] = account.id
        self.reply()

    async def remove_inbound_user(self, tag, email):
        self.check_connection(tag)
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
        self.service._user_sync.RETRY_INITIAL_DELAY = 0.01
        self.addAsyncCleanup(self.service.close)

    def user_data(self, *tags, user=None):
        if user is None:
            user = self.user
        return service_pb2.UserData(
            user=service_pb2.User(id=user.id, username=user.username, key=user.key),
            inbounds=[service_pb2.Inbound(tag=tag) for tag in tags],
        )

    async def sync(self, *tags, user=None):
        stream = MagicMock(send_message=AsyncMock())
        stream.__aiter__.return_value = [self.user_data(*tags, user=user)]
        await self.service.SyncUsers(stream)

    def snapshot(self, *users):
        return MagicMock(
            recv_message=AsyncMock(return_value=service_pb2.UsersData(users_data=users)),
            send_message=AsyncMock(),
        )

    def accounts(self, user, *tags):
        return {
            (tag, f"{user.id}.{user.username}"): generate_uuid(user.key)
            for tag in tags
        }

    async def wait_for_users(self, expected):
        async def wait():
            while self.api.users != expected:
                await asyncio.sleep(0.01)

        await asyncio.wait_for(wait(), timeout=2)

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
        self.assertEqual(self.api.users, self.accounts(user, "first"))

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

    async def test_sync_retries_partial_add_without_another_update(self):
        self.api.calls_until_failure = 2
        await self.sync("first", "second")
        self.assertEqual(len(self.api.tags), 1)
        await self.assert_membership(*self.api.tags)

        await self.wait_for_users(self.accounts(self.user, "first", "second"))
        await self.assert_membership("first", "second")

    async def test_live_stream_applies_other_user_and_retries_latest_disable(self):
        other = User(id=2, username="other", key=UPDATED_KEY)
        self.api.lose_next_reply = True
        consumed = asyncio.Event()
        finish = asyncio.Event()

        async def messages():
            yield self.user_data("first")
            self.assertEqual(self.api.users, self.accounts(self.user, "first"))
            self.api.unavailable_tags.add("first")
            yield self.user_data()
            yield self.user_data("second", user=other)
            consumed.set()
            await finish.wait()

        stream = MagicMock(send_message=AsyncMock())
        stream.__aiter__.side_effect = messages
        task = asyncio.create_task(self.service.SyncUsers(stream))
        try:
            await asyncio.wait_for(consumed.wait(), timeout=2)
            expected = self.accounts(other, "second")
            self.assertEqual(self.api.users, self.accounts(self.user, "first") | expected)
            self.api.unavailable_tags.clear()
            await self.wait_for_users(expected)
            self.assertIsNone(await self.storage.list_users(self.user.id))
            stored = await self.storage.list_users(other.id)
            self.assertEqual([inbound.tag for inbound in stored.inbounds], ["second"])
            self.assertFalse(task.done())
        finally:
            finish.set()
            await asyncio.wait_for(task, timeout=2)

    async def test_background_retry_uses_newest_credentials(self):
        self.api.lose_next_reply = True
        await self.sync("first")
        self.api.unavailable_tags.add("first")
        updated = User(id=self.user.id, username="renamed", key=UPDATED_KEY)
        await self.sync("first", user=updated)

        self.api.unavailable_tags.clear()
        await self.wait_for_users(self.accounts(updated, "first"))
        await self.assert_credentials(updated)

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
        await self.sync("first")
        self.assertEqual(self.api.tags, {"first"})

        await self.sync()
        await self.assert_membership()

    async def test_repopulate_removes_omitted_user_after_lost_add_reply(self):
        self.api.lose_next_reply = True
        await self.sync("first")
        self.assertEqual(self.api.tags, {"first"})

        stream = self.snapshot()
        await self.service.RepopulateUsers(stream)
        stream.send_message.assert_awaited_once()
        await self.assert_membership()

    async def test_sync_restores_user_after_lost_remove_reply(self):
        await self.sync("first")
        self.api.lose_next_reply = True
        await self.sync()
        self.assertEqual(self.api.tags, set())

        await self.sync("first")
        await self.assert_membership("first")

    async def test_warm_snapshot_restores_matching_storage_after_lost_remove_reply(self):
        stream = self.snapshot(self.user_data("first"))
        await self.service.RepopulateUsers(stream)
        self.api.lose_next_reply = True
        await self.sync()
        stored = await self.storage.list_users(self.user.id)
        self.assertEqual(stored.inbounds, [self.inbounds["first"]])
        self.assertEqual(self.api.users, {})

        await self.service.RepopulateUsers(stream)
        await self.assert_membership("first")
        self.assertFalse(self.service._user_sync.uncertain)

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

    async def test_failed_snapshot_applies_healthy_users_and_queues_local_retry(self):
        other = User(id=2, username="other", key=UPDATED_KEY)
        stream = self.snapshot(
            self.user_data("first"), self.user_data("second", user=other)
        )
        self.api.unavailable_tags.add("first")

        with self.assertRaises(ConnectionRefusedError):
            await self.service.RepopulateUsers(stream)
        stream.send_message.assert_not_awaited()
        self.assertEqual(self.api.users, self.accounts(other, "second"))

        self.api.unavailable_tags.clear()
        await self.wait_for_users(
            self.accounts(self.user, "first") | self.accounts(other, "second")
        )
        stream.send_message.assert_not_awaited()

    def cold_snapshot(self):
        users_data = []
        for uid in range(1, XRAY_SNAPSHOT_BATCH_SIZE + 2):
            user = User(id=uid, username=f"user{uid}", key=f"{uid:032x}")
            users_data.append(self.user_data("first", "second", user=user))
        return self.snapshot(*users_data)

    async def test_permanent_snapshot_error_waits_for_in_flight_user(self):
        other = User(id=2, username="other", key=UPDATED_KEY)
        self.api.users.update(self.accounts(self.user, "first"))
        original_add = self.api.add_inbound_user
        started, release = asyncio.Event(), asyncio.Event()

        async def delayed_add(tag, account):
            if tag == "second":
                started.set()
                await release.wait()
            await original_add(tag, account)

        self.api.add_inbound_user = delayed_add
        stream = self.snapshot(self.user_data("first"), self.user_data("second", user=other))
        task = asyncio.create_task(self.service.RepopulateUsers(stream))
        try:
            await asyncio.wait_for(started.wait(), timeout=2)
            self.assertTrue(self.service._user_sync.lock.locked())
        finally:
            release.set()
            with self.assertRaises(EmailExistsError):
                await task
        stream.send_message.assert_not_awaited()
        self.assertIsNone(await self.storage.list_users(self.user.id))
        self.assertEqual((await self.storage.list_users(other.id)).inbounds, [self.inbounds["second"]])

    async def test_cold_snapshot_limits_calls_and_precedes_incremental_disable(self):
        original_add = self.api.add_inbound_user
        batch_started, release = asyncio.Event(), asyncio.Event()
        active = 0
        peak = 0

        async def delayed_add(tag, account):
            nonlocal active, peak
            active += 1
            try:
                peak = max(active, peak)
                if active == XRAY_SNAPSHOT_BATCH_SIZE:
                    batch_started.set()
                await release.wait()
                await original_add(tag, account)
            finally:
                active -= 1

        self.api.add_inbound_user = delayed_add
        stream = self.cold_snapshot()
        task = asyncio.create_task(self.service.RepopulateUsers(stream))
        try:
            await asyncio.wait_for(batch_started.wait(), timeout=2)
            disable = asyncio.create_task(self.sync())
            await asyncio.sleep(0)
            self.assertFalse(disable.done())
        finally:
            release.set()
            await task
        await disable
        self.assertEqual(peak, XRAY_SNAPSHOT_BATCH_SIZE)
        stream.send_message.assert_awaited_once()
        self.assertIsNone(await self.storage.list_users(1))
        self.assertEqual(len(self.api.users), 2 * XRAY_SNAPSHOT_BATCH_SIZE)

    async def test_cancelled_cold_snapshot_drains_calls_before_next_snapshot(self):
        original_add = self.api.add_inbound_user
        batch_started = asyncio.Event()

        async def lose_reply(tag, account):
            await original_add(tag, account)
            if len(self.api.users) == XRAY_SNAPSHOT_BATCH_SIZE:
                batch_started.set()
            await asyncio.Future()

        self.api.add_inbound_user = lose_reply
        stream = self.cold_snapshot()
        task = asyncio.create_task(self.service.RepopulateUsers(stream))
        try:
            await asyncio.wait_for(batch_started.wait(), timeout=2)
        finally:
            task.cancel()
            with self.assertRaises(asyncio.CancelledError):
                await task

        stream.send_message.assert_not_awaited()
        await self.service.RepopulateUsers(self.snapshot())
        self.assertEqual(self.api.users, {})
        self.assertEqual(await self.storage.list_users(), [])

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

    async def test_uncertain_shadowsocks_add_is_removed_before_retry(self):
        inbound = self.inbounds["first"]
        inbound.protocol = "shadowsocks"
        members = []
        async def add(tag, account):
            members.append((tag, account.email))
            self.api.reply()

        async def remove(tag, email):
            members.remove((tag, email))

        self.api.add_inbound_user = add
        self.api.remove_inbound_user = remove
        self.api.lose_next_reply = True
        await self.sync("first")
        await self.sync("first")
        self.assertEqual(members, [("first", "1.tester")])
        await self.sync()
        self.assertEqual(members, [])

    async def test_sync_updates_key_after_lost_add_reply(self):
        self.api.lose_next_reply = True
        await self.sync("first")
        self.assertEqual(self.api.tags, {"first"})
        updated = User(id=self.user.id, username=self.user.username, key=UPDATED_KEY)

        await self.sync("first", user=updated)

        await self.assert_credentials(updated)

    async def test_sync_renames_user_after_lost_add_reply(self):
        self.api.lose_next_reply = True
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
        await self.sync("first")
        self.assertEqual(self.api.users["first", email], stale_credential)

        await self.sync("first")

        await self.assert_credentials(self.user)

    async def test_sync_rejects_duplicate_reply_for_another_email(self):
        self.api.lose_next_reply = True
        await self.sync("first")
        error = EmailExistsError("User already exists", "2.other")
        self.api.add_inbound_user = AsyncMock(side_effect=error)

        with self.assertRaises(EmailExistsError) as raised:
            await self.sync("first")
        self.assertIs(raised.exception, error)

    async def test_sync_rejects_missing_reply_for_another_email(self):
        await self.sync("first")
        self.api.lose_next_reply = True
        await self.sync()
        error = EmailNotFoundError("User not found", "2.other")
        self.api.remove_inbound_user = AsyncMock(side_effect=error)

        with self.assertRaises(EmailNotFoundError) as raised:
            await self.sync()
        self.assertIs(raised.exception, error)

    async def test_background_retry_recovers_failed_xray_restart_restore(self):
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

        await self.wait_for_users(expected_users)
        stream.send_message.assert_awaited_once()

    async def test_close_cancels_active_background_retry(self):
        retrying = asyncio.Event()
        cancelled = asyncio.Event()

        async def add_inbound_user(tag, account):
            self.api.check_connection(tag)
            retrying.set()
            try:
                await asyncio.Future()
            finally:
                cancelled.set()

        self.api.calls_until_failure = 1
        self.api.add_inbound_user = add_inbound_user
        await self.sync("first")
        await asyncio.wait_for(retrying.wait(), timeout=2)

        await asyncio.wait_for(self.service.close(), timeout=2)

        self.assertTrue(cancelled.is_set())
        await self.assert_membership()
