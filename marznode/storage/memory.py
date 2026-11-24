"""Storage backend for storing marznode data in memory"""

from .base import BaseStorage
from ..models import User, Inbound


class MemoryStorage(BaseStorage):
    """A storage backend for marznode.
    note that this isn't fit to use in production since data gets wiped on restarts
    so if Marzneshin is down users are lost until it gets back up
    """

    def __init__(self):
        self.storage = dict({"users": {}, "inbounds": {}})
        self._owners: dict[str, object] = {}

    async def list_users(self, user_id: int | None = None) -> list[User] | User | None:
        if user_id is not None:
            return self.storage["users"].get(user_id)
        return list(self.storage["users"].values())

    async def list_inbounds(
        self, tag: list[str] | str | None = None, include_users: bool = False
    ) -> list[Inbound] | Inbound | None:
        if tag is not None:
            if isinstance(tag, str):
                return self.storage["inbounds"][tag]
            return [
                self.storage["inbounds"][t]
                for t in tag
                if t in self.storage["inbounds"]
            ]
        return list(self.storage["inbounds"].values())

    async def list_inbound_users(self, tag: str) -> list[User]:
        users = []
        for user in self.storage["users"].values():
            for inbound in user.inbounds:
                if inbound.tag == tag:
                    users.append(user)
                    break
        return users

    async def remove_user(self, user: User) -> None:
        del self.storage["users"][user.id]

    async def update_user_inbounds(self, user: User, inbounds: list[Inbound]) -> None:
        if self.storage["users"].get(user.id):
            self.storage["users"][user.id].inbounds = inbounds
        user.inbounds = inbounds
        self.storage["users"][user.id] = user

    def register_inbound(self, inbound: Inbound) -> None:
        if inbound.tag in self.storage["inbounds"]:
            raise ValueError(f"Duplicate inbound tag {inbound.tag!r}")
        self.storage["inbounds"][inbound.tag] = inbound

    def validate_inbounds(self, owner: object, inbounds: list[Inbound]) -> None:
        seen = set()
        for inbound in inbounds:
            tag = inbound.tag
            if tag in seen or (
                tag in self.storage["inbounds"] and self._owners.get(tag) is not owner
            ):
                raise ValueError(f"Duplicate inbound tag {tag!r}")
            seen.add(tag)

    def replace_inbounds(self, owner: object, inbounds: list[Inbound]) -> None:
        self.validate_inbounds(owner, inbounds)
        new_tags = {i.tag for i in inbounds}
        retired = {
            tag for tag, current_owner in self._owners.items()
            if current_owner is owner and tag not in new_tags
        }
        if retired:
            self._remove_inbounds(retired)
        for inbound in inbounds:
            self._owners[inbound.tag] = owner
            self.storage["inbounds"][inbound.tag] = inbound

    def remove_inbound(self, inbound: Inbound | str) -> None:
        tag = inbound if isinstance(inbound, str) else inbound.tag
        self._remove_inbounds({tag})

    def _remove_inbounds(self, tags: set[str]) -> None:
        for tag in tags:
            self._owners.pop(tag, None)
            self.storage["inbounds"].pop(tag, None)
        for user in self.storage["users"].values():
            user.inbounds = [inbound for inbound in user.inbounds if inbound.tag not in tags]

    async def flush_users(self):
        self.storage["users"] = {}
