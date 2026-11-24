"""run xray and capture the logs"""

import asyncio
import atexit
import logging
import re
from collections import deque
from contextlib import suppress

from anyio import (
    BrokenResourceError,
    ClosedResourceError,
    WouldBlock,
    create_memory_object_stream,
)
from anyio.streams.memory import MemoryObjectReceiveStream

from ._config import XrayConfig
from ._utils import get_version

logger = logging.getLogger(__name__)


class XrayCore:
    """runs and captures xray logs"""

    def __init__(self, executable_path: str, assets_path: str):
        self.executable_path = executable_path
        self.assets_path = assets_path

        self.version = get_version(executable_path)
        self._process = None
        self.restarting = False

        self._snd_streams = []
        self._logs_buffer = deque(maxlen=100)
        self._env = {"XRAY_LOCATION_ASSET": assets_path}
        self.stop_event = asyncio.Event()

        atexit.register(lambda: asyncio.run(self.stop()) if self.running else None)

    async def start(self, config: XrayConfig):
        if self.running:
            raise RuntimeError("Xray is started already")

        if config.get("log", {}).get("loglevel") in ("none", "error"):
            config["log"]["loglevel"] = "warning"

        process = await asyncio.create_subprocess_exec(
            self.executable_path,
            "run",
            "-config",
            "stdin:",
            env=self._env,
            stdin=asyncio.subprocess.PIPE,
            stderr=asyncio.subprocess.PIPE,
            stdout=asyncio.subprocess.PIPE,
        )
        self._process = process
        process.stdin.write(str.encode(config.to_json()))
        await process.stdin.drain()
        process.stdin.close()
        await process.stdin.wait_closed()
        logger.info("Xray core %s started", self.version)

        logs_stm = self.get_logs_stm()
        asyncio.create_task(self.__capture_process_logs(process))

        async def reach_startup_result(stream):
            async for line in stream:
                if line == b"" or re.match(
                    r".*\[Warning] core: Xray \d+\.\d+\.\d+ started", line.decode()
                ):  # either start or die
                    return

        async with logs_stm:
            with suppress(asyncio.TimeoutError):
                await asyncio.wait_for(reach_startup_result(logs_stm), timeout=4)

    async def stop(self):
        """stops xray if it is started"""
        process = self._process
        self._process = None
        if process is None or process.returncode is not None:
            return

        with suppress(ProcessLookupError):
            process.terminate()
        try:
            await asyncio.wait_for(process.wait(), timeout=3)
        except asyncio.TimeoutError:
            logger.debug("killing xray process")
            with suppress(ProcessLookupError):
                process.kill()
            await process.wait()

    async def restart(self, config: XrayConfig):
        """restart xray"""
        if self.restarting is True:
            return

        try:
            self.restarting = True
            logger.warning("Restarting Xray core")
            await self.stop()
            await self.start(config)
        finally:
            self.restarting = False

    async def __capture_process_logs(self, process):
        """Keep draining the process pipes even when a log reader falls behind."""

        async def capture_stream(stream):
            while True:
                output = await stream.readline()
                for stm in self._snd_streams.copy():
                    try:
                        stm.send_nowait(output)
                    except WouldBlock:
                        continue
                    except (ClosedResourceError, BrokenResourceError):
                        self._snd_streams.remove(stm)
                self._logs_buffer.append(output)
                if output == b"":
                    return

        await asyncio.gather(
            capture_stream(process.stderr), capture_stream(process.stdout)
        )

        await process.communicate()
        logger.warning("Xray stopped/died")
        if self._process is process:
            self.stop_event.set()

    def get_logs_stm(self) -> MemoryObjectReceiveStream:
        new_snd_stm, new_rcv_stm = create_memory_object_stream(self._logs_buffer.maxlen)
        self._snd_streams.append(new_snd_stm)
        return new_rcv_stm

    def get_buffer(self):
        """makes a copy of the buffer, so it could be read multiple times
        the buffer is never cleared in case logs from xray's exit are useful"""
        return self._logs_buffer.copy()

    @property
    def running(self):
        return self._process is not None and self._process.returncode is None

    @property
    def failed(self):
        return self._process is not None and self._process.returncode is not None
