"""start up and run marznode"""

import asyncio
import logging
import os
import signal
import sys
from contextlib import AsyncExitStack
from time import monotonic

from grpclib.health.service import Health
from grpclib.server import Server

from marznode import config
from marznode.backends.hysteria2.hysteria2_backend import HysteriaBackend
from marznode.backends.xray.xray_backend import XrayBackend
from marznode.config import (
    HYSTERIA_EXECUTABLE_PATH,
    HYSTERIA_CONFIG_PATH,
    XRAY_CONFIG_PATH,
    HYSTERIA_ENABLED,
    XRAY_ENABLED,
    XRAY_EXECUTABLE_PATH,
    XRAY_ASSETS_PATH,
)
from marznode.service import MarzService
from marznode.storage import MemoryStorage
from marznode.utils.ssl import generate_keypair, create_secure_context

logger = logging.getLogger(__name__)

# The TLS panel client probes every 10 seconds with a 2-second connect timeout.
_PANEL_RECONNECT_WINDOW = 13


async def main():
    """start up and run xray and the service"""
    started_at = monotonic()
    if config.INSECURE:
        ssl_context = None
    else:
        if not all(
            (os.path.isfile(config.SSL_CERT_FILE), os.path.isfile(config.SSL_KEY_FILE))
        ):
            logger.info("Generating a keypair for Marznode.")
            generate_keypair(config.SSL_KEY_FILE, config.SSL_CERT_FILE)

        if not os.path.isfile(config.SSL_CLIENT_CERT_FILE):
            logger.error("No certificate provided for the client; exiting.")
            sys.exit(1)
        ssl_context = create_secure_context(
            config.SSL_CERT_FILE,
            config.SSL_KEY_FILE,
            trusted=config.SSL_CLIENT_CERT_FILE,
        )

    storage = MemoryStorage()
    backends = {}
    if XRAY_ENABLED:
        backends["xray"] = XrayBackend(
            XRAY_EXECUTABLE_PATH,
            XRAY_ASSETS_PATH,
            XRAY_CONFIG_PATH,
            storage,
        )
    if HYSTERIA_ENABLED:
        backends["hysteria2"] = HysteriaBackend(
            HYSTERIA_EXECUTABLE_PATH, HYSTERIA_CONFIG_PATH, storage
        )

    stopped = asyncio.Event()
    loop = asyncio.get_running_loop()
    async with AsyncExitStack() as cleanup:
        for sig in (signal.SIGINT, signal.SIGTERM):
            loop.add_signal_handler(sig, stopped.set)
            cleanup.callback(loop.remove_signal_handler, sig)
        for backend in backends.values():
            if stopped.is_set():
                return
            cleanup.push_async_callback(backend.stop)
            await backend.start()

        service = MarzService(storage, backends)
        cleanup.push_async_callback(service.close)
        server = Server([service, Health()])
        if ssl_context is not None:
            remaining = _PANEL_RECONNECT_WINDOW - (monotonic() - started_at)
            if remaining > 0:
                logger.info("Waiting %.1fs for the panel to detect disconnect", remaining)
                try:
                    await asyncio.wait_for(stopped.wait(), remaining)
                except asyncio.TimeoutError:
                    pass
        if stopped.is_set():
            return
        await server.start(config.SERVICE_ADDRESS, config.SERVICE_PORT, ssl=ssl_context)
        try:
            logger.info(
                "Node service running on %s:%i", config.SERVICE_ADDRESS, config.SERVICE_PORT
            )
            await stopped.wait()
        finally:
            server.close()
            try:
                await asyncio.wait_for(server.wait_closed(), timeout=1)
            except asyncio.TimeoutError:
                logger.info("Closing node with panel connections still open")
