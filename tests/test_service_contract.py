import asyncio
from pathlib import Path
import socket
import tempfile
import unittest
from unittest.mock import AsyncMock, Mock, patch

from grpclib import GRPCError, Status
from grpclib.client import Channel
from grpclib.server import Server

from marznode.backends.hysteria2 import hysteria2_backend
from marznode.backends.xray import xray_backend
from marznode.models import Inbound, User
from marznode.service import service_pb2 as pb
from marznode.service.service import MarzService
from marznode.service.service_grpc import MarzServiceStub
from marznode.storage import MemoryStorage


def user_data(uid, *tags):
    return pb.UserData(
        user=pb.User(id=uid, username=f"user{uid}", key="key"),
        inbounds=[pb.Inbound(tag=tag) for tag in tags],
    )


class ServiceContractTest(unittest.IsolatedAsyncioTestCase):
    async def asyncSetUp(self):
        self.storage = MemoryStorage()
        self.backend = Mock(
            add_user=AsyncMock(), remove_user=AsyncMock(),
            contains_tag=lambda tag: tag == "local",
        )
        self.inbound = Inbound(tag="local", protocol="vless", config={})
        self.storage.replace_inbounds(self.backend, [self.inbound])
        self.service = MarzService(self.storage, {"proxy": self.backend})
        self.addAsyncCleanup(self.service.close)
        server = Server([self.service])
        sock = socket.socket()
        sock.bind(("127.0.0.1", 0))
        host, port = sock.getsockname()
        await server.start(sock=sock)
        self.addAsyncCleanup(server.wait_closed)
        self.addCleanup(server.close)
        channel = Channel(host, port)
        self.addCleanup(channel.close)
        self.stub = MarzServiceStub(channel)

    async def test_half_closed_stream_returns_empty_and_accepts_revocation(self):
        self.assertEqual(await self.stub.SyncUsers([user_data(1, "local")]), pb.Empty())
        self.assertIsNotNone(await self.storage.list_users(1))
        self.assertEqual(await self.stub.SyncUsers([user_data(1)]), pb.Empty())
        self.assertIsNone(await self.storage.list_users(1))

    async def test_all_named_backend_methods_return_not_found(self):
        for method, request in (
            (self.stub.FetchBackendConfig, pb.Backend(name="absent")),
            (self.stub.GetBackendStats, pb.Backend(name="absent")),
            (self.stub.RestartBackend, pb.RestartBackendRequest(backend_name="absent")),
            (self.stub.StreamBackendLogs, pb.BackendLogsRequest(backend_name="absent")),
        ):
            with self.subTest(request=request), self.assertRaises(GRPCError) as error:
                await method(request)
            self.assertEqual(error.exception.status, Status.NOT_FOUND)

    async def test_bad_snapshot_and_stream_leave_memberships_and_intent_intact(self):
        await self.stub.SyncUsers([user_data(1, "local")])
        with self.assertRaises(GRPCError) as error:
            await self.stub.RepopulateUsers(pb.UsersData(users_data=[
                user_data(2, "local"), user_data(3, "missing")
            ]))
        self.assertEqual(error.exception.status, Status.INVALID_ARGUMENT)
        with self.assertRaises(GRPCError) as error:
            await self.stub.SyncUsers([user_data(1, "local", "missing")])
        self.assertEqual(error.exception.status, Status.INVALID_ARGUMENT)
        self.assertEqual(set(self.service._user_sync.targets), {1})
        self.assertEqual(self.service._user_sync.targets[1][1], ["local"])
        self.assertEqual([u.id for u in await self.storage.list_users()], [1])
        self.backend.add_user.assert_awaited_once()
        self.backend.remove_user.assert_not_awaited()

    async def test_inventory_rejects_collisions_and_drops_retired_targets(self):
        other = Mock()
        spare = Inbound(tag="spare", protocol="vless", config={})
        for owner, candidates in (
            (other, [spare, self.inbound]), (self.backend, [spare, spare])
        ):
            with self.assertRaisesRegex(ValueError, "Duplicate inbound tag"):
                self.storage.replace_inbounds(owner, candidates)
            self.assertEqual(await self.storage.list_inbounds(), [self.inbound])

        await self.stub.SyncUsers([user_data(1, "local")])
        self.storage.replace_inbounds(self.backend, [])
        await self.service._user_sync.restore(self.backend, {"local"})
        self.storage.replace_inbounds(other, [self.inbound])
        self.assertIsNone(await self.storage.list_users(1))
        self.assertEqual(self.service._user_sync.targets, {})

    async def test_bulk_retirement_preserves_other_backend_and_membership_order(self):
        other = Mock()
        keep, drop = [
            Inbound(tag=tag, protocol="vless", config={}) for tag in ("keep", "drop")
        ]
        foreign = Inbound(tag="other", protocol="hysteria2", config={})
        self.storage.replace_inbounds(other, [foreign])
        self.storage.replace_inbounds(self.backend, [self.inbound, drop, keep])
        user = User(id=1, username="test", key="key")
        await self.storage.update_user_inbounds(user, [drop, foreign, self.inbound, keep])

        self.storage.replace_inbounds(self.backend, [keep])

        self.assertEqual(user.inbounds, [foreign, keep])
        self.assertEqual(await self.storage.list_inbounds(), [foreign, keep])
        with self.assertRaises(ValueError):
            self.storage.replace_inbounds(self.backend, [foreign])


class RestartCancellationTest(unittest.IsolatedAsyncioTestCase):
    async def test_cancelled_rpc_finishes_restart_and_replay_before_shutdown(self):
        directory = self.enterContext(tempfile.TemporaryDirectory())
        storage = MemoryStorage()
        with (
            patch.object(xray_backend, "XrayCore") as xray_runner,
            patch.object(hysteria2_backend, "Hysteria") as hysteria_runner,
        ):
            xray_path = Path(directory, "xray.json")
            hysteria_path = Path(directory, "hysteria.yaml")
            xray = xray_backend.XrayBackend("", directory, str(xray_path), storage)
            hysteria = hysteria2_backend.HysteriaBackend("", str(hysteria_path), storage)
        for backend, runner, path, config in (
            (xray, xray_runner, xray_path, '{"inbounds": []}'),
            (hysteria, hysteria_runner, hysteria_path, "listen: :443\n"),
        ):
            with self.subTest(backend=backend.backend_type):
                runner.return_value.start = AsyncMock()
                runner.return_value.stop = AsyncMock()
                backend._wait_ready = AsyncMock()
                self.addAsyncCleanup(backend.stop)
                service = MarzService(storage, {backend.backend_type: backend})
                self.addAsyncCleanup(service.close)
                replaying, release, done = asyncio.Event(), asyncio.Event(), asyncio.Event()

                async def restore(restarted_backend):
                    replaying.set()
                    await release.wait()
                    await service._user_sync.restore(restarted_backend)
                    done.set()

                backend.configure_user_replay(service._user_sync.lock, restore)
                request = pb.RestartBackendRequest(
                    backend_name=backend.backend_type,
                    config=pb.BackendConfig(configuration=config),
                )
                stream = Mock(recv_message=AsyncMock(return_value=request), send_message=AsyncMock())
                handler = asyncio.create_task(service.RestartBackend(stream))
                try:
                    await asyncio.wait_for(replaying.wait(), 1)
                    handler.cancel()
                    with self.assertRaises(asyncio.CancelledError):
                        await handler
                    closing = asyncio.create_task(service.close())
                    await asyncio.sleep(0)
                    self.assertFalse(closing.done())
                finally:
                    release.set()
                await asyncio.wait_for(closing, 1)
                self.assertTrue(done.is_set())
                self.assertEqual(path.read_text(), config)
                stream.send_message.assert_not_awaited()


class UsageTest(unittest.IsolatedAsyncioTestCase):
    def setUp(self):
        self.first = Mock(get_usages=AsyncMock())
        self.second = Mock(get_usages=AsyncMock())
        self.service = MarzService(MemoryStorage(), {"a": self.first, "b": self.second})
        self.addAsyncCleanup(self.service.close)

    async def poll(self, send=None):
        if send is None:
            send = AsyncMock()
        await self.service.FetchUsersStats(Mock(recv_message=AsyncMock(), send_message=send))
        return {s.uid: s.usage for s in send.await_args.args[0].users_stats}

    async def test_failed_collection_and_send_keep_already_reset_deltas(self):
        self.first.get_usages.side_effect = [{1: 10}, {1: 2}, {2: 7}, {}]
        self.second.get_usages.side_effect = [OSError("core offline"), {1: 6}, {}, {}]
        with self.assertRaises(OSError):
            await self.poll()
        with self.assertRaises(ConnectionError):
            await self.poll(AsyncMock(side_effect=ConnectionError("client disconnected")))
        self.assertEqual(await self.poll(), {1: 18, 2: 7})
        self.assertEqual(await self.poll(), {})

    async def test_cancelled_destructive_read_is_shared_with_next_poll(self):
        collecting, release = asyncio.Event(), asyncio.Event()

        async def finish_read():
            collecting.set()
            await release.wait()
            return {1: 7}

        self.first.get_usages.return_value = {1: 3}
        self.second.get_usages.side_effect = finish_read
        cancelled = asyncio.create_task(self.poll())
        await asyncio.wait_for(collecting.wait(), 1)
        cancelled.cancel()
        with self.assertRaises(asyncio.CancelledError):
            await cancelled
        release.set()
        self.assertEqual(await self.poll(), {1: 10})
        self.first.get_usages.assert_awaited_once()
        self.second.get_usages.assert_awaited_once()

    async def test_concurrent_polls_serialize_collection_and_send(self):
        sending, release = asyncio.Event(), asyncio.Event()

        async def wait_for_send(_response):
            sending.set()
            await release.wait()

        self.first.get_usages.side_effect = [{1: 11}, {1: 5}]
        self.second.get_usages.return_value = {}
        first = asyncio.create_task(self.poll(AsyncMock(side_effect=wait_for_send)))
        await asyncio.wait_for(sending.wait(), 1)
        second = asyncio.create_task(self.poll())
        await asyncio.sleep(0)
        self.first.get_usages.assert_awaited_once()
        release.set()
        self.assertEqual(await first, {1: 11})
        self.assertEqual(await second, {1: 5})
