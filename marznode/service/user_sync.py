"""Reconcile controller intent with confirmed and uncertain backend memberships."""

import asyncio
import logging
from dataclasses import dataclass

from grpclib import GRPCError, Status
from grpclib.exceptions import StreamTerminatedError

from marznode.backends.abstract_backend import VPNBackend
from marznode.backends.hysteria2.hysteria2_backend import HysteriaBackend
from marznode.backends.xray.api.exceptions import (
    EmailExistsError,
    EmailNotFoundError,
    XConnectionError,
    XrayError,
)
from marznode.backends.xray.xray_backend import XrayBackend
from marznode.models import Inbound, User
from marznode.storage import BaseStorage

logger = logging.getLogger(__name__)
TRANSPORT_ERRORS = (OSError, asyncio.TimeoutError, StreamTerminatedError, XConnectionError)
UNCERTAIN_ERRORS = TRANSPORT_ERRORS + (asyncio.CancelledError,)
RESTORE_ERRORS = TRANSPORT_ERRORS + (XrayError,)
REPLAY_BACKENDS = (XrayBackend, HysteriaBackend)


@dataclass
class UncertainMembership:
    backend: VPNBackend
    user: User
    inbound: Inbound


class UserSync:
    RETRY_INITIAL_DELAY = 1.0
    RETRY_MAX_DELAY = 30.0

    def __init__(self, storage: BaseStorage, backends: dict[str, VPNBackend]):
        self.storage = storage
        self.backends = backends
        self.lock = asyncio.Lock()
        self.targets: dict[int, tuple[User, list[str]]] = {}
        self.uncertain: dict[int, dict[str, UncertainMembership]] = {}
        self._retry_ids: set[int] = set()
        self._retry_task: asyncio.Task | None = None
        self._closed = False
        for backend in backends.values():
            if isinstance(backend, REPLAY_BACKENDS):
                backend.configure_user_replay(self.lock, self.restore)

    def set_target(self, user: User, tags: list[str]):
        self.targets[user.id] = (user, list(dict.fromkeys(tags)))

    async def validate_tags(self, tags: set[str]):
        inbounds = await self.storage.list_inbounds(tag=list(tags))
        missing = tags.difference(i.tag for i in inbounds)
        if missing:
            raise GRPCError(
                Status.INVALID_ARGUMENT, f"Unknown inbound tags: {sorted(missing)!r}"
            )

    def _defer(self, uid: int):
        if self._closed:
            return
        self._retry_ids.add(uid)
        if self._retry_task is None:
            logger.warning("Deferring backend membership update for user %s", uid)
            self._retry_task = asyncio.create_task(self._retry())

    async def _retry(self):
        delay = self.RETRY_INITIAL_DELAY
        try:
            while self._retry_ids:
                await asyncio.sleep(delay)
                for uid in list(self._retry_ids):
                    async with self.lock:
                        if uid not in self._retry_ids:
                            continue
                        try:
                            await self.reconcile(uid)
                        except Exception:
                            logger.exception("Backend membership retry failed for user %s", uid)
                delay = min(delay * 2, self.RETRY_MAX_DELAY)
        finally:
            self._retry_task = None

    async def close(self):
        self._closed = True
        if self._retry_task is not None:
            self._retry_task.cancel()
            await asyncio.gather(self._retry_task, return_exceptions=True)
            self._retry_task = None
        self._retry_ids.clear()

    def _backend(self, tag: str):
        for backend in self.backends.values():
            if backend.contains_tag(tag):
                return backend
        raise LookupError(f"No backend for inbound {tag!r}")

    async def _apply(self, user: User, inbound: Inbound, present: bool):
        backend = self._backend(inbound.tag)
        pending = self.uncertain.get(user.id, {})
        retry = inbound.tag in pending
        email = f"{user.id}.{user.username}"
        try:
            if present:
                try:
                    await backend.add_user(user, inbound)
                except EmailExistsError as error:
                    if not retry or error.email != email:
                        raise
                    # Xray confirms the email but does not report its key.
                    await backend.remove_user(user, inbound)
                    await backend.add_user(user, inbound)
            else:
                try:
                    await backend.remove_user(user, inbound)
                except EmailNotFoundError as error:
                    if not retry or error.email != email:
                        raise
        except UNCERTAIN_ERRORS as error:
            if not isinstance(backend, REPLAY_BACKENDS):
                raise
            self.uncertain.setdefault(user.id, {})[inbound.tag] = (
                UncertainMembership(backend, user, inbound)
            )
            self._defer(user.id)
            if isinstance(error, asyncio.CancelledError):
                raise
            return error
        if retry:
            del pending[inbound.tag]
            if not pending:
                del self.uncertain[user.id]

    async def reconcile(self, uid: int) -> Exception | None:
        """Return the transient backend error if completion was deferred."""
        self._retry_ids.discard(uid)
        user, tags = self.targets[uid]
        stored = await self.storage.list_users(uid)
        inbounds = await self.storage.list_inbounds(tag=tags)
        pending = self.uncertain.get(uid, {})
        if (
            stored is not None
            and not pending
            and inbounds
            and stored.username == user.username
            and stored.key == user.key
            and stored.inbounds == inbounds
        ):
            return None
        current = {i.tag: i for i in stored.inbounds} if stored else {}
        desired = {i.tag: i for i in inbounds}
        # A lost first add can leave a real account without a storage entry.
        # Remove every obsolete identity before installing new credentials.
        for tag in dict.fromkeys((*current, *pending)):
            if tag in pending:
                account, inbound = pending[tag].user, pending[tag].inbound
            else:
                account, inbound = stored, current[tag]
            same_account = account.username == user.username and account.key == user.key
            if tag in desired and same_account:
                continue
            error = await self._apply(account, inbound, False)
            if error is not None:
                return error
            if tag in current:
                del current[tag]
                await self.storage.update_user_inbounds(stored, list(current.values()))

        for tag, inbound in desired.items():
            if tag in current and tag not in pending:
                continue
            error = await self._apply(user, inbound, True)
            if error is not None:
                return error
            current[tag] = inbound
            await self.storage.update_user_inbounds(user, list(current.values()))

        if not tags:
            if stored is not None:
                await self.storage.remove_user(stored)
            del self.targets[uid]
        elif not current:
            await self.storage.update_user_inbounds(user, [])

    async def restore(self, backend: VPNBackend, retired_tags=()):
        """A new core has none of the memberships installed by the old core."""
        affected = set()
        if retired_tags:
            for uid, (user, tags) in self.targets.items():
                if any(tag in retired_tags for tag in tags):
                    self.set_target(user, [tag for tag in tags if tag not in retired_tags])
                    affected.add(uid)
        for user in await self.storage.list_users():
            kept = [i for i in user.inbounds if not backend.contains_tag(i.tag)]
            if len(kept) != len(user.inbounds):
                self.targets.setdefault(user.id, (user, [i.tag for i in user.inbounds]))
                affected.add(user.id)
                await self.storage.update_user_inbounds(user, kept)

        for uid, entries in list(self.uncertain.items()):
            for tag, entry in list(entries.items()):
                if entry.backend is backend:
                    del entries[tag]
                    affected.add(uid)
            if not entries:
                del self.uncertain[uid]

        for uid, (_, tags) in list(self.targets.items()):
            if uid in affected or any(backend.contains_tag(tag) for tag in tags):
                try:
                    await self.reconcile(uid)
                except RESTORE_ERRORS:
                    logger.exception("Failed to restore backend memberships for user %s", uid)
