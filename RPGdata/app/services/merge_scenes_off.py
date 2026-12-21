"""Разово выключает «Объединять сцены для игроков» в уже сохранённых играх.

Раньше настройка стояла включённой у всех игр, но почти ничего не делала.
Теперь она открывает игрокам открытую часть чужих сцен, и в идущих играх
это стало бы сюрпризом. Новые игры начинают с выключенной (Settings).
Отметка в Redis не даёт снять настройку второй раз, если мастер потом
включит её сам.
"""

from __future__ import annotations

from app.infrastructure.redis_service import redis_client

DONE_KEY = "once:merge_scenes_off"
_GAME_KEYS = ("launched:*", "session:*")
_PATH = "$.settings.merge_scenes_for_players"


async def turn_off_merge_scenes_once() -> int:
    if await redis_client.exists(DONE_KEY):
        return 0
    count = 0
    for pattern in _GAME_KEYS:
        async for key in redis_client.scan_iter(pattern):
            kind = await redis_client.type(key)
            if (kind.decode() if isinstance(kind, bytes) else kind) != "ReJSON-RL":
                continue
            current = await redis_client.json().get(key, _PATH)
            if current and current[0] is True:
                await redis_client.json().set(key, _PATH, False)
                count += 1
    await redis_client.set(DONE_KEY, "1")
    return count
