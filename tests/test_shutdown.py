import asyncio
import os
from pathlib import Path
import socket
import sys
import unittest

from grpclib.client import Channel

from marznode.service.service_grpc import MarzServiceStub
from marznode.service.service_pb2 import Empty


class ShutdownTest(unittest.IsolatedAsyncioTestCase):
    async def test_sigterm_exits_with_idle_panel_channel(self):
        with socket.socket() as reserved:
            reserved.bind(("127.0.0.1", 0))
            port = reserved.getsockname()[1]
        root = Path(__file__).resolve().parents[1]
        process = await asyncio.create_subprocess_exec(
            sys.executable, str(root / "marznode.py"), cwd=root,
            env=dict(os.environ, SERVICE_ADDRESS="127.0.0.1", SERVICE_PORT=str(port),
                     INSECURE="true", XRAY_ENABLED="false", HYSTERIA_ENABLED="false",
                     SING_BOX_ENABLED="false"),
            stdout=asyncio.subprocess.PIPE, stderr=asyncio.subprocess.STDOUT,
        )
        channel = Channel("127.0.0.1", port)
        try:
            while True:
                line = await asyncio.wait_for(process.stdout.readline(), 5)
                self.assertTrue(line, "node exited before listening")
                if b"Node service running" in line:
                    break
            await MarzServiceStub(channel).FetchBackends(Empty(), timeout=3)
            process.terminate()
            self.assertEqual(await asyncio.wait_for(process.wait(), 4), 0)
        finally:
            channel.close()
            if process.returncode is None:
                process.kill()
                await process.wait()
