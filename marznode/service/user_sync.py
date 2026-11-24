"""Reconcile controller intent with confirmed and uncertain backend memberships."""

import asyncio
import logging
from dataclasses import dataclass

from grpclib.exceptions import StreamTerminatedError

from marznode.backends.abstract_backend import VPNBackend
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


@dataclass
class UncertainMembership:
    backend: XrayBackend
    user: User
    inbound: Inbound


class UserSync:
    def __init__(self, storage: BaseStorage, backends: dict[str, VPNBackend]):
        self.storage = storage
        self.backends = backends
        self.lock = asyncio.Lock()
        self.targets: dict[int, tuple[User, list[str]]] = {}
        self.uncertain: dict[int, dict[str, UncertainMembership]] = {}
        for backend in backends.values():
            if isinstance(backend, XrayBackend):
                backend.configure_user_replay(self.lock, self.restore)

    def set_target(self, user: User, tags: list[str]):
        self.targets[user.id] = (user, list(dict.fromkeys(tags)))

    def _backend(self, tag: str):
        for backend in self.backends.values():
            if backend.contains_tag(tag):
                return backend
        raise LookupError(f"No backend for inbound {tag!r}")

    async def _apply(self, user: User, inbound: Inbound, present: bool):
        backend = self._backend(inbound.tag)
        pending = self.uncertain.get(user.id, {})
        retry = inbound.tag in pending
        try:
            if present:
                await backend.add_user(user, inbound)
            else:
                await backend.remove_user(user, inbound)
        except (EmailExistsError, EmailNotFoundError) as error:
            expected_error = EmailExistsError if present else EmailNotFoundError
            if not (
                retry
                and isinstance(error, expected_error)
                and error.email == f"{user.id}.{user.username}"
            ):
                raise
            if present:
                # A duplicate confirms the email, but Xray does not report its key.
                # Keep the pending entry until replacement succeeds.
                await backend.remove_user(user, inbound)
                await backend.add_user(user, inbound)
        except UNCERTAIN_ERRORS:
            if isinstance(backend, XrayBackend):
                self.uncertain.setdefault(user.id, {})[inbound.tag] = (
                    UncertainMembership(backend, user, inbound)
                )
            raise
        if retry:
            del pending[inbound.tag]
            if not pending:
                del self.uncertain[user.id]

    async def reconcile(self, uid: int):
        user, tags = self.targets[uid]
        stored = await self.storage.list_users(uid)
        current = {i.tag: i for i in stored.inbounds} if stored else {}
        desired = {i.tag: i for i in await self.storage.list_inbounds(tag=tags)}
        pending = self.uncertain.get(uid, {})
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
            await self._apply(account, inbound, False)
            if tag in current:
                del current[tag]
                await self.storage.update_user_inbounds(stored, list(current.values()))

        for tag, inbound in desired.items():
            if tag in current and tag not in pending:
                continue
            await self._apply(user, inbound, True)
            current[tag] = inbound
            await self.storage.update_user_inbounds(user, list(current.values()))

        if not tags:
            if stored is not None:
                await self.storage.remove_user(stored)
            del self.targets[uid]
        elif not current:
            await self.storage.update_user_inbounds(user, [])

    async def restore(self, backend: XrayBackend):
        """A new core has none of the memberships installed by the old core."""
        affected = set()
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
                    logger.exception("Failed to restore Xray memberships for user %s", uid)
