import asyncio
import logging
import tempfile
from collections import deque
from contextlib import asynccontextmanager, suppress
from pathlib import Path

import yaml
from anyio import (
    BrokenResourceError,
    ClosedResourceError,
    WouldBlock,
    create_memory_object_stream,
)

from ._utils import get_version

logger = logging.getLogger(__name__)


class Hysteria:
    def __init__(self, executable_path: str):
        self._executable_path = executable_path
        self._process = None
        self._snd_streams = set()
        self._logs_buffer = deque(maxlen=100)
        self._capture_task = None
        self.version = get_version(executable_path)

    async def start(self, config: dict):
        if self.running:
            raise RuntimeError("Hysteria is already running")
        if self._capture_task is not None:
            await self._capture_task

        file = tempfile.NamedTemporaryFile(mode="w", suffix=".yaml", delete=False)
        path = Path(file.name)
        try:
            with file:
                yaml.safe_dump(config, file)
            process = await asyncio.create_subprocess_exec(
                self._executable_path, "server", "-c", str(path),
                stdout=asyncio.subprocess.PIPE, stderr=asyncio.subprocess.STDOUT,
            )
        except BaseException:
            path.unlink(missing_ok=True)
            raise
        self._process = process
        self._capture_task = asyncio.create_task(self._capture(process, path))

    @property
    def running(self):
        return self._process is not None and self._process.returncode is None

    async def stop(self):
        process = self._process
        if self.running:
            with suppress(ProcessLookupError):
                process.terminate()
            try:
                await asyncio.wait_for(process.wait(), timeout=3)
            except asyncio.TimeoutError:
                with suppress(ProcessLookupError):
                    process.kill()
                await process.wait()
        if self._capture_task is not None:
            await self._capture_task
            self._capture_task = None
        self._process = None

    async def _capture(self, process, path):
        try:
            while True:
                try:
                    line = await process.stdout.readuntil(b"\n")
                except asyncio.LimitOverrunError as error:
                    line = await process.stdout.readexactly(error.consumed)
                except asyncio.IncompleteReadError as error:
                    if error.partial:
                        self._publish(error.partial)
                    break
                self._publish(line)
            await process.wait()
            self._publish(b"")
        finally:
            path.unlink(missing_ok=True)
            logger.info("Hysteria exited with status %s", process.returncode)

    def _publish(self, line):
        self._logs_buffer.append(line)
        for stream in self._snd_streams.copy():
            try:
                stream.send_nowait(line)
            except WouldBlock:
                continue
            except (BrokenResourceError, ClosedResourceError):
                self._snd_streams.discard(stream)

    @asynccontextmanager
    async def subscribe(self):
        sender, receiver = create_memory_object_stream(self._logs_buffer.maxlen)
        self._snd_streams.add(sender)
        try:
            async with sender, receiver:
                yield receiver
        finally:
            self._snd_streams.discard(sender)

    def get_buffer(self):
        return self._logs_buffer.copy()
