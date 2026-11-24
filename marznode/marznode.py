"""start up and run marznode"""

import asyncio
import logging
import os
import signal
import sys
from time import monotonic

from grpclib.health.service import Health
from grpclib.server import Server

from marznode import config
from marznode.backends.hysteria2.hysteria2_backend import HysteriaBackend
from marznode.backends.singbox.singbox_backend import SingBoxBackend
from marznode.backends.xray.xray_backend import XrayBackend
from marznode.config import (
    HYSTERIA_EXECUTABLE_PATH,
    HYSTERIA_CONFIG_PATH,
    XRAY_CONFIG_PATH,
    HYSTERIA_ENABLED,
    XRAY_ENABLED,
    XRAY_EXECUTABLE_PATH,
    XRAY_ASSETS_PATH,
    SING_BOX_ENABLED,
    SING_BOX_EXECUTABLE_PATH,
    SING_BOX_CONFIG_PATH,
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
    backends = dict()
    if XRAY_ENABLED:
        xray_backend = XrayBackend(
            XRAY_EXECUTABLE_PATH,
            XRAY_ASSETS_PATH,
            XRAY_CONFIG_PATH,
            storage,
        )
        await xray_backend.start()
        backends.update({"xray": xray_backend})
    if HYSTERIA_ENABLED:
        hysteria_backend = HysteriaBackend(
            HYSTERIA_EXECUTABLE_PATH, HYSTERIA_CONFIG_PATH, storage
        )
        await hysteria_backend.start()
        backends.update({"hysteria2": hysteria_backend})
    if SING_BOX_ENABLED:
        sing_box_backend = SingBoxBackend(
            SING_BOX_EXECUTABLE_PATH, SING_BOX_CONFIG_PATH, storage
        )
        await sing_box_backend.start()
        backends.update({"sing-box": sing_box_backend})

    service = MarzService(storage, backends)
    server = Server([service, Health()])
    stopped = asyncio.Event()
    loop = asyncio.get_running_loop()
    signals = (signal.SIGINT, signal.SIGTERM)
    for sig in signals:
        loop.add_signal_handler(sig, stopped.set)
    listening = False
    try:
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
        listening = True
        logger.info(
            "Node service running on %s:%i", config.SERVICE_ADDRESS, config.SERVICE_PORT
        )
        await stopped.wait()
    finally:
        try:
            if listening:
                server.close()
                try:
                    await asyncio.wait_for(server.wait_closed(), timeout=1)
                except asyncio.TimeoutError:
                    logger.info("Closing node with panel connections still open")
        finally:
            await service.close()
            for name, backend in backends.items():
                try:
                    await backend.stop()
                except Exception:
                    logger.exception("Failed to stop %s during shutdown", name)
            for sig in signals:
                loop.remove_signal_handler(sig)
