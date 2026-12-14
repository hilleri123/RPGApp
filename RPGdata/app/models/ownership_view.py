"""Плоский вид «предметы владельца» поверх контейнеров и прежнего владения."""

from __future__ import annotations

from sqlalchemy import inspect


def _loaded(obj, attr: str) -> bool:
    try:
        return attr not in inspect(obj).unloaded
    except Exception:
        return True


def loaded_owned_items(owner) -> list:
    out: list = []
    seen: set = set()

    def add(item) -> None:
        if item is None or item.id in seen:
            return
        seen.add(item.id)
        out.append(item)

    if _loaded(owner, "containers"):
        for container in owner.containers or []:
            if not _loaded(container, "links"):
                continue
            for link in container.links or []:
                if _loaded(link, "item"):
                    add(link.item)
    if _loaded(owner, "owned_item_links"):
        for link in owner.owned_item_links or []:
            if _loaded(link, "item"):
                add(link.item)
    return out
