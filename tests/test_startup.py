import asyncio
import os
import unittest
from contextlib import ExitStack
from unittest.mock import AsyncMock, Mock, patch

from marznode import marznode


class StartupTest(unittest.IsolatedAsyncioTestCase):
    async def run_node(self, *, insecure, initialization_seconds, stop_early=False):
        stopped = asyncio.Event()
        startup_waits = []

        async def wait_for(awaitable, timeout):
            if not server.start.await_count:
                startup_waits.append(timeout)
                if not stop_early:
                    awaitable.close()
                    raise asyncio.TimeoutError
                stopped.set()
            return await awaitable

        server = Mock(
            start=AsyncMock(side_effect=lambda *a, **kw: stopped.set()),
            wait_closed=AsyncMock(),
        )
        with ExitStack() as stack:
            stack.enter_context(patch.object(marznode.config, "INSECURE", insecure))
            stack.enter_context(
                patch.object(marznode.os.path, "isfile", return_value=True)
            )
            stack.enter_context(patch.object(marznode.asyncio, "wait_for", wait_for))
            stack.enter_context(
                patch.object(marznode.asyncio, "Event", return_value=stopped)
            )
            stack.enter_context(
                patch.multiple(
                    marznode,
                    XrayBackend=Mock(return_value=AsyncMock(spec=marznode.XrayBackend)),
                    monotonic=Mock(side_effect=[0, initialization_seconds]),
                    create_secure_context=Mock(return_value=object()),
                    Server=Mock(return_value=server),
                )
            )
            await marznode.main()
        return startup_waits, server

    async def test_tls_counts_backend_startup_toward_disconnect_window(self):
        waits, server = await self.run_node(insecure=False, initialization_seconds=4)
        self.assertEqual(waits, [9])
        server.start.assert_awaited_once()

    async def test_slow_tls_startup_listens_immediately(self):
        waits, server = await self.run_node(insecure=False, initialization_seconds=14)
        self.assertEqual(waits, [])
        server.start.assert_awaited_once()

    async def test_grpcio_listens_immediately(self):
        waits, server = await self.run_node(insecure=True, initialization_seconds=0)
        self.assertEqual(waits, [])
        server.start.assert_awaited_once()

    async def test_shutdown_during_wait_does_not_open_listener(self):
        waits, server = await self.run_node(
            insecure=False, initialization_seconds=0, stop_early=True
        )
        self.assertEqual(waits, [13])
        server.start.assert_not_awaited()

    async def test_backend_startup_failure_stops_xray(self):
        xray = AsyncMock(spec=marznode.XrayBackend)
        xray.start.side_effect = RuntimeError("failed to start Xray")
        with (
            patch.object(marznode.config, "INSECURE", True),
            patch.object(marznode, "XrayBackend", return_value=xray),
            self.assertRaisesRegex(RuntimeError, "failed to start"),
        ):
            await marznode.main()
        xray.stop.assert_awaited_once()

    async def test_incompatible_backend_flags_abort_before_startup(self):
        for name, value in (
            ("HYSTERIA_ENABLED", "yes"), ("SING_BOX_ENABLED", "1"), ("XRAY_ENABLED", "false")
        ):
            with (
                self.subTest(name=name),
                patch.dict(os.environ, {name: value}),
                patch.object(marznode, "XrayBackend") as backend,
                patch.object(marznode, "Server") as server,
                self.assertRaisesRegex(ValueError, name),
            ):
                await marznode.main()
            backend.assert_not_called()
            server.assert_not_called()
