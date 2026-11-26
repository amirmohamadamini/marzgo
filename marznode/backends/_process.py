import asyncio
from collections.abc import Callable
from contextlib import suppress


async def terminate_process(
    process: asyncio.subprocess.Process, *, on_timeout: Callable[[], None] | None = None
) -> None:
    with suppress(ProcessLookupError):
        process.terminate()
    try:
        await asyncio.wait_for(process.wait(), timeout=3)
    except asyncio.TimeoutError:
        if on_timeout is not None:
            on_timeout()
        with suppress(ProcessLookupError):
            process.kill()
        await process.wait()
