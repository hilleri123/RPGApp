from __future__ import annotations

import uuid
from redis.commands.json.path import Path
from sqlalchemy.future import select
from sqlalchemy.orm import selectinload
from typing import List, Optional
from datetime import datetime
from pydantic import BaseModel
from app.infrastructure.redis_service import redis_client
from app import models, scheme
from app.logger import logger
from app.infrastructure.database import get_async_session as get_db
from .session_manager import session_manager


LOBBY_KEY_PREFIX = "lobby"
# Лобби, куда два дня никто не заходил и ничего не менял, Redis удаляет сам.
# Каждое действие человека продлевает срок заново (touch).
LOBBY_IDLE_SECONDS = 2 * 24 * 60 * 60


async def give_lobbies_a_lifetime() -> int:
    """Лобби без срока (созданные до него) получают его отсчётом от сейчас."""
    count = 0
    async for key in redis_client.scan_iter(f"{LOBBY_KEY_PREFIX}:*"):
        if await redis_client.ttl(key) == -1:
            await redis_client.expire(key, LOBBY_IDLE_SECONDS)
            count += 1
    return count


async def _can_run_scenario(db, user: models.User | None, scenario: models.Scenario) -> bool:
    """Мастер лобби берёт в игру только сценарий, который ему доступен."""
    if user is None:
        return False
    from fastapi import HTTPException

    from app.auth.permissions import PERM_READ
    from app.routes.scenarios.access import require_scenario_access

    try:
        await require_scenario_access(db, user, scenario, PERM_READ)
    except HTTPException:
        return False
    return True


class CurrentLobbyManager:

    def __init__(self, lobby_id: str):
        self.lobby_id = lobby_id
    
    def _lobby_key(self) -> str:
        return f"{LOBBY_KEY_PREFIX}:{self.lobby_id}"

    def _m_path(self, field_name: str) -> Path:
        assert field_name in scheme.Lobby.__fields__, f"Поле {field_name} отсутствует в модели"
        return Path(f'.{field_name}')
    
    
    async def touch(self) -> None:
        """Кто-то зашёл или что-то поменял: лобби живёт ещё два дня."""
        await redis_client.expire(self._lobby_key(), LOBBY_IDLE_SECONDS)

    async def delete_lobby(self):
        """Полностью удаляет лобби"""
        await redis_client.json().delete(self._lobby_key())
    
    async def add_to_lobby(self, user: models.User):
        await redis_client.json().arrappend(
            self._lobby_key(),
            self._m_path('users'),
            scheme.User.model_validate(user).model_dump(mode="json")
        )
    
    async def remove_from_lobby(self, user: models.User):
        if not await self.lobby_exists():
            return

        users = await redis_client.json().get(
            self._lobby_key(),
            self._m_path('users')
        ) or []

        new_users = [u for u in users if str(u.get("id")) != str(user.id)]
        if len(new_users) == len(users):
            return

        await redis_client.json().set(
            self._lobby_key(),
            self._m_path('users'),
            new_users,
        )
    
    async def lobby_exists(self) -> bool:
        return await redis_client.exists(self._lobby_key()) == 1

    async def set_telegram_chat(self, chat_id: int, thread_id: int | None) -> bool:
        """Группа, где лобби создали командой бота. Туда уйдёт PDF с итогами игры."""
        if not await self.lobby_exists():
            return False
        await redis_client.json().set(self._lobby_key(), self._m_path("telegram_chat_id"), int(chat_id))
        await redis_client.json().set(
            self._lobby_key(), self._m_path("telegram_thread_id"), int(thread_id) if thread_id else None
        )
        return True

    async def set_telegram_topic(self, topic_id: int) -> bool:
        if not await self.lobby_exists():
            return False
        await redis_client.json().set(
            self._lobby_key(),
            self._m_path("telegram_topic_id"),
            int(topic_id),
        )
        return True
    
    async def select_lobby_scenario(self, scenario_id: uuid.UUID, user: models.User | None) -> bool:
        scenario: models.Scenario | None = None
        characters: list[dict] = []
        async for db in get_db():
            stmt = select(models.Scenario).options(
                selectinload(models.Scenario.user),
                selectinload(models.Scenario.characters)
                .selectinload(models.PlayerCharacter.owned_item_links)
                .selectinload(models.ItemOwnership.item)
            ).where(models.Scenario.id == scenario_id)
            result = await db.execute(stmt)
            scenario = result.scalars().first()
            # Запущенная копия выбирается отдельным действием: тут только заготовка.
            if scenario is None or scenario.is_session_snapshot:
                return False
            if not await _can_run_scenario(db, user, scenario):
                return False
            characters = [scheme.PlayerCharacterOut.model_validate(c).model_dump(mode="json") for c in scenario.characters]
        if scenario is None:
            return False
        await redis_client.json().set(
                self._lobby_key(),
                self._m_path('scenario'),
                scheme.Scenario.model_validate(scenario).model_dump(mode="json")
            )
        await redis_client.json().set(
                self._lobby_key(),
                self._m_path('characters'),
                characters
            )
        await redis_client.json().set(
                self._lobby_key(),
                self._m_path('campaign_id'),
                None,
            )
        # Без сброса старт поднимал бы ранее выбранный запущенный сценарий,
        # хотя в лобби уже показана эта заготовка.
        await redis_client.json().set(self._lobby_key(), self._m_path('launched_scenario_id'), None)
        await redis_client.json().set(self._lobby_key(), self._m_path('party_id'), None)
        await self._suggest_tags(scenario_id)
        await redis_client.json().set(self._lobby_key(), Path('.imported_characters'), [])
        players = await redis_client.json().get(
            self._lobby_key(),
            self._m_path('players')
        ) or []
        players_to_set = []
        for player_data in players:
            player = scheme.Player(**player_data)
            player.character_id = None
            player.application_id = None
            player.is_ready = False
            players_to_set.append(player.model_dump(mode='json'))
        await redis_client.json().set(
                self._lobby_key(),
                self._m_path('players'),
                players_to_set
            )
        
        return True

    async def _bindings_for_launched_scenario(
        self,
        db,
        launched_scenario_id: uuid.UUID,
    ) -> dict[str, dict]:
        """user_id_str -> {character_id, application_id?, character_dict?} for lobby prefill."""
        bindings: dict[str, dict] = {}

        char_stmt = select(models.PlayerCharacter).where(
            models.PlayerCharacter.id.in_(
                select(models.CharacterScenario.character_id).where(
                    models.CharacterScenario.scenario_id == launched_scenario_id
                )
            ),
            models.PlayerCharacter.bound_user_id.is_not(None),
        )
        for ch in (await db.execute(char_stmt)).scalars().all():
            bindings[str(ch.bound_user_id)] = {
                "character_id": ch.id,
                "application_id": None,
            }

        # Fallback: last approach session player assignments (covers detached app chars).
        last_gs_id = (
            await db.execute(
                select(models.GameSession.id)
                .where(models.GameSession.launched_scenario_id == launched_scenario_id)
                .order_by(models.GameSession.created_at.desc())
                .limit(1)
            )
        ).scalar_one_or_none()
        if last_gs_id:
            players = (
                await db.execute(
                    select(models.Player).where(
                        models.Player.game_session_id == last_gs_id,
                        models.Player.character_id.is_not(None),
                    )
                )
            ).scalars().all()
            char_ids = [p.character_id for p in players if p.character_id]
            apps_by_pc: dict[uuid.UUID, models.CharacterApplication] = {}
            if char_ids:
                from app.services.application_entity_service import (
                    character_dict_from_application,
                    sync_application_character_from_application,
                )

                app_rows = (
                    await db.execute(
                        select(models.CharacterApplication)
                        .where(models.CharacterApplication.player_character_id.in_(char_ids))
                        .options(
                            selectinload(models.CharacterApplication.player_character)
                            .selectinload(models.PlayerCharacter.owned_item_links)
                            .selectinload(models.ItemOwnership.item),
                        )
                    )
                ).scalars().all()
                for app in app_rows:
                    if app.player_character_id:
                        await sync_application_character_from_application(db, app)
                        apps_by_pc[app.player_character_id] = app

            for p in players:
                uid = str(p.user_id)
                if uid in bindings:
                    continue
                cid = p.character_id
                if not cid:
                    continue
                app = apps_by_pc.get(cid)
                entry: dict = {"character_id": cid, "application_id": None}
                if app is not None:
                    entry["application_id"] = app.id
                    entry["character_dict"] = character_dict_from_application(app)
                bindings[uid] = entry

        prefs = (
            await db.execute(
                select(models.LaunchedScenarioPlayer).where(
                    models.LaunchedScenarioPlayer.launched_scenario_id == launched_scenario_id
                )
            )
        ).scalars().all()
        for pref in prefs:
            uid = str(pref.user_id)
            entry = bindings.get(uid) or {"character_id": None, "application_id": None}
            if entry.get("character_id") != pref.character_id:
                entry["character_id"] = pref.character_id
                entry["application_id"] = None
                entry.pop("character_dict", None)
            if pref.color:
                entry["color"] = pref.color
            bindings[uid] = entry

        # Enrich scenario-bound chars that are also application pool rows.
        bound_cids = [b["character_id"] for b in bindings.values() if b.get("character_id")]
        if bound_cids:
            from app.services.application_entity_service import character_dict_from_application

            app_rows = (
                await db.execute(
                    select(models.CharacterApplication)
                    .where(models.CharacterApplication.player_character_id.in_(bound_cids))
                    .options(
                        selectinload(models.CharacterApplication.player_character)
                        .selectinload(models.PlayerCharacter.owned_item_links)
                        .selectinload(models.ItemOwnership.item),
                    )
                )
            ).scalars().all()
            apps_by_pc = {a.player_character_id: a for a in app_rows if a.player_character_id}
            for entry in bindings.values():
                cid = entry.get("character_id")
                app = apps_by_pc.get(cid) if cid else None
                if app is not None:
                    entry["application_id"] = app.id
                    entry["character_dict"] = character_dict_from_application(app)

        return bindings

    async def _apply_bindings_to_lobby_players(
        self,
        bindings: dict[str, dict],
    ) -> None:
        players = await redis_client.json().get(
            self._lobby_key(),
            self._m_path("players"),
        ) or []
        if not players:
            return

        imported = await redis_client.json().get(
            self._lobby_key(), Path(".imported_characters")
        ) or []
        imported_ids = {str(c.get("id")) for c in imported}

        players_to_set = []
        for player_data in players:
            player = scheme.Player(**player_data)
            uid = str(player.user.id) if player.user else None
            binding = bindings.get(uid) if uid else None
            if binding and binding.get("character_id"):
                player.character_id = binding["character_id"]
                player.application_id = binding.get("application_id")
                char_dict = binding.get("character_dict")
                if char_dict and str(char_dict.get("id")) not in imported_ids:
                    imported.append(char_dict)
                    imported_ids.add(str(char_dict.get("id")))
            else:
                player.character_id = None
                player.application_id = None
            if binding and binding.get("color"):
                player.color = binding["color"]
            players_to_set.append(player.model_dump(mode="json"))

        await redis_client.json().set(
            self._lobby_key(),
            self._m_path("players"),
            players_to_set,
        )
        await redis_client.json().set(
            self._lobby_key(),
            Path(".imported_characters"),
            imported,
        )

    async def select_lobby_launched_scenario(
        self,
        launched_scenario_id: uuid.UUID,
        user: models.User | None,
    ) -> bool:
        scenario_payload: dict | None = None
        characters: list[dict] = []
        bindings: dict[str, dict] = {}

        async for db in get_db():
            stmt = (
                select(models.Scenario)
                .where(models.Scenario.id == launched_scenario_id)
                .options(selectinload(models.Scenario.user))
            )
            scenario = (await db.execute(stmt)).scalars().first()
            if not scenario or not scenario.is_session_snapshot:
                return False
            if scenario.lifecycle_status == "closed":
                return False
            if not await _can_run_scenario(db, user, scenario):
                return False

            char_stmt = (
                select(models.PlayerCharacter)
                .where(
                    models.PlayerCharacter.id.in_(
                        select(models.CharacterScenario.character_id).where(
                            models.CharacterScenario.scenario_id == launched_scenario_id
                        )
                    )
                )
                .options(
                    selectinload(models.PlayerCharacter.owned_item_links).selectinload(
                        models.ItemOwnership.item
                    )
                )
            )
            chars = (await db.execute(char_stmt)).scalars().all()
            characters = [
                scheme.PlayerCharacterOut.model_validate(c).model_dump(mode="json") for c in chars
            ]
            scenario_payload = scheme.Scenario.model_validate(scenario).model_dump(mode="json")
            bindings = await self._bindings_for_launched_scenario(db, launched_scenario_id)
            await db.commit()

        if scenario_payload is None:
            return False

        await redis_client.json().set(
            self._lobby_key(),
            self._m_path("scenario"),
            scenario_payload,
        )
        await redis_client.json().set(
            self._lobby_key(),
            self._m_path("characters"),
            characters,
        )
        await redis_client.json().set(
            self._lobby_key(),
            self._m_path("launched_scenario_id"),
            str(launched_scenario_id),
        )
        await redis_client.json().set(self._lobby_key(), self._m_path("campaign_id"), None)
        await redis_client.json().set(self._lobby_key(), self._m_path("party_id"), None)
        await self._suggest_tags(launched_scenario_id)

        await self._apply_bindings_to_lobby_players(bindings)
        return True

    async def _set_tags(self, tags: list[str]) -> None:
        await redis_client.json().set(self._lobby_key(), self._m_path("session_tags"), tags)

    async def _suggest_tags(self, scenario_id: uuid.UUID) -> None:
        """Сценарий сменился: предлагаем тег прошлой игры по нему."""
        from app.services.session_tags import suggested_tags

        async for db in get_db():
            await self._set_tags(await suggested_tags(db, scenario_id))

    async def select_lobby_tags(self, tags: list[str]) -> bool:
        from app.services.session_tags import pool_tag_keys

        scenario = await redis_client.json().get(self._lobby_key(), self._m_path("scenario"))
        if not scenario:
            return False
        async for db in get_db():
            pool = await pool_tag_keys(db, uuid.UUID(str(scenario["id"])))
        await self._set_tags([key for key in dict.fromkeys(tags) if key in pool])
        return True

    async def select_lobby_party(self, party_id: uuid.UUID) -> bool:
        # Партия должна принадлежать выбранному запущенному сценарию: иначе
        # start_approach падал на чужой партии уже при старте сессии.
        launched_raw = await redis_client.json().get(
            self._lobby_key(), self._m_path("launched_scenario_id")
        )
        if not launched_raw:
            return False
        async for db in get_db():
            party = await db.get(models.ScenarioParty, party_id)
            if party is None or str(party.launched_scenario_id) != str(launched_raw):
                return False
        await redis_client.json().set(
            self._lobby_key(),
            self._m_path("party_id"),
            str(party_id),
        )
        return True

    async def _apply_carryover_to_lobby_players(self, campaign: models.Campaign) -> None:
        carryover = campaign.carryover_state
        if not carryover or campaign.current_step_index <= 0:
            return
        chars_by_user = carryover.get("characters_by_user") or {}
        players = await redis_client.json().get(
            self._lobby_key(),
            self._m_path("players"),
        )
        if not players:
            return
        changed = False
        for player in players:
            uid = str(player.get("user", {}).get("id", ""))
            ch = chars_by_user.get(uid)
            if ch and ch.get("id"):
                player["character_id"] = str(ch["id"])
                player["is_ready"] = True
                changed = True
        if changed:
            await redis_client.json().set(
                self._lobby_key(),
                self._m_path("players"),
                players,
            )

    async def select_lobby_campaign(self, campaign_id: uuid.UUID, user: models.User | None) -> bool:
        from app.services.campaign_service import _load_campaign

        launched_id: uuid.UUID | None = None
        async for db in get_db():
            campaign = await _load_campaign(db, campaign_id)
            if not campaign:
                return False
            if user is None or (campaign.master_id != user.id and not user.is_admin):
                return False
            links = sorted(campaign.scenario_links or [], key=lambda x: x.order_num)
            if not links:
                return False
            launched_id = campaign.launched_scenario_id
            if launched_id is None:
                step = min(campaign.current_step_index, len(links) - 1)
                scenario_id = links[step].scenario_id
                ok = await self.select_lobby_scenario(scenario_id, user)
            else:
                ok = await self.select_lobby_launched_scenario(launched_id, user)
            if not ok:
                return False
            await redis_client.json().set(
                self._lobby_key(),
                self._m_path("campaign_id"),
                str(campaign_id),
            )
            await self._apply_carryover_to_lobby_players(campaign)
            return True
        return False
    
    async def _clear_player_character(self, *, player_id: uuid.UUID | None = None, user_id: uuid.UUID | None = None) -> bool:
        if player_id is None and user_id is None:
            return False
        players = await redis_client.json().get(
            self._lobby_key(),
            self._m_path('players'),
        )
        if not players:
            return False
        for player_ind, player in enumerate(players):
            if player_id is not None and str(player.get("id")) == str(player_id):
                break
            if user_id is not None and str((player.get("user") or {}).get("id")) == str(user_id):
                break
        else:
            return False
        players[player_ind].pop("character_id", None)
        players[player_ind].pop("application_id", None)
        players[player_ind].pop("character", None)
        players[player_ind]["is_ready"] = False
        await redis_client.json().set(
            self._lobby_key(),
            self._m_path('players'),
            players,
        )
        return True

    async def _assign_player_character(
        self,
        user: models.User,
        *,
        character_id: uuid.UUID,
        application_id: uuid.UUID | None = None,
    ) -> bool:
        players = await redis_client.json().get(
            self._lobby_key(),
            self._m_path('players'),
        )
        if not players:
            return False
        # Один персонаж — один игрок: второй выбор того же персонажа отклоняем.
        for player in players:
            if str((player.get("user") or {}).get("id")) == str(user.id):
                continue
            if str(player.get("character_id") or "") == str(character_id):
                return False
        for player_ind, player in enumerate(players):
            if str((player.get("user") or {}).get("id")) != str(user.id):
                continue
            players[player_ind]["character_id"] = str(character_id)
            if application_id is not None:
                players[player_ind]["application_id"] = str(application_id)
            else:
                players[player_ind].pop("application_id", None)
            players[player_ind].pop("character", None)
            await redis_client.json().set(
                self._lobby_key(),
                self._m_path('players'),
                players,
            )
            return True
        return False

    async def force_player_deselect_character(
        self,
        player_id: uuid.UUID,
        user_id: uuid.UUID | None = None,
    ) -> bool:
        if await self._clear_player_character(player_id=player_id):
            return True
        if user_id is not None:
            return await self._clear_player_character(user_id=user_id)
        return False

    async def became_player(self, db_user: models.User, player_create: scheme.PlayerCreate) -> bool:
        ok = await self.remove_user(db_user)
        if not ok:
            return ok
        user = scheme.User.model_validate(db_user)
        
        db_player = models.Player(
            **player_create.model_dump(exclude={"application_id"}, exclude_none=True),
            user_id=user.id,
        )
        async for db in get_db():
            db.add(db_player)
            await db.commit()
            await db.refresh(db_player)
            result = await db.execute(select(models.Player).where(
                models.Player.id == db_player.id).options(
                selectinload(models.Player.user)))
            db_player = result.scalars().first()

        player = scheme.Player.model_validate(db_player)

        # Prefill character if this launched scenario was played before by this user.
        launched_raw = await redis_client.json().get(
            self._lobby_key(),
            self._m_path("launched_scenario_id"),
        )
        if launched_raw:
            try:
                launched_id = uuid.UUID(str(launched_raw))
            except (TypeError, ValueError):
                launched_id = None
            if launched_id:
                async for db in get_db():
                    bindings = await self._bindings_for_launched_scenario(db, launched_id)
                    await db.commit()
                binding = bindings.get(str(user.id))
                if binding and binding.get("color"):
                    player.color = binding["color"]
                if binding and binding.get("character_id"):
                    player.character_id = binding["character_id"]
                    player.application_id = binding.get("application_id")
                    char_dict = binding.get("character_dict")
                    if char_dict:
                        imported = await redis_client.json().get(
                            self._lobby_key(), Path(".imported_characters")
                        ) or []
                        if not any(str(c.get("id")) == str(char_dict.get("id")) for c in imported):
                            imported.append(char_dict)
                            await redis_client.json().set(
                                self._lobby_key(),
                                Path(".imported_characters"),
                                imported,
                            )

        players = await redis_client.json().get(
            self._lobby_key(),
            self._m_path('players')
        )
        players.append(player.model_dump(mode='json'))
        await redis_client.json().set(
            self._lobby_key(),
            self._m_path('players'),
            players
        )
        return True
    
    async def player_select_character(self, user: models.User, character_id: uuid.UUID) -> bool:
        cid = character_id if isinstance(character_id, uuid.UUID) else uuid.UUID(str(character_id))
        # Только персонаж выбранного сценария. Персонажи из заявок идут через
        # player_select_application_character, где проверяется владелец заявки.
        characters = await redis_client.json().get(
            self._lobby_key(), self._m_path("characters")
        ) or []
        if not any(str(c.get("id")) == str(cid) for c in characters):
            return False
        return await self._assign_player_character(user, character_id=cid, application_id=None)
    
    async def player_deselect_character(self, user: models.User) -> bool:
        return await self._clear_player_character(user_id=user.id)

    async def player_ready(self, user: models.User, is_ready: bool) -> bool:
        return await self._player_set(
            lambda p: p["user"]["id"] == str(user.id), 
            "is_ready", is_ready)
    
    async def player_select_color(self, user: models.User, color: str) -> bool:
        return await self._player_set(
            lambda p: p["user"]["id"] == str(user.id), 
            "color", color)

    async def _player_set(self, check, key: str, value) -> bool:
        players = await redis_client.json().get(
            self._lobby_key(),
            self._m_path('players')
        )
        logger.debug(f"{players=} {key=} {value=}")
        for player_ind, player in enumerate(players):
            if check(player):
                break
        else:
            return False
        logger.debug(f"{player=} {player_ind=} {key=} {value=}")
        players[player_ind][key] = value if not isinstance(value, uuid.UUID) else str(value)
        await redis_client.json().set(
            self._lobby_key(),
            self._m_path('players'),
            players
        )
        return True

    async def remove_user(self, user: models.User):
        users = await redis_client.json().get(
            self._lobby_key(),
            self._m_path('users')
        )
        before_len = len(users)
        users = [u for u in users if u["id"] != str(user.id)]
        if before_len == len(users):
            return False
        await redis_client.json().set(
            self._lobby_key(),
            self._m_path('users'),
            users
        )
        return True
    
    async def is_banned(self, user: models.User) -> bool:
        try:
            banned = await redis_client.json().get(
                self._lobby_key(),
                self._m_path('banned_user_ids'),
            )
        except Exception:
            # Лобби, созданные до появления поля, путь не содержат.
            return False
        return str(user.id) in {str(b) for b in (banned or [])}

    async def _ban_user_id(self, user_id: uuid.UUID) -> None:
        try:
            banned = await redis_client.json().get(
                self._lobby_key(),
                self._m_path('banned_user_ids'),
            ) or []
        except Exception:
            banned = []
        if str(user_id) in {str(b) for b in banned}:
            return
        banned.append(str(user_id))
        await redis_client.json().set(
            self._lobby_key(),
            self._m_path('banned_user_ids'),
            banned,
        )

    async def _get_field(self, name: str, default):
        """Поле лобби с дефолтом: лобби, созданные до появления поля, пути не содержат."""
        try:
            value = await redis_client.json().get(self._lobby_key(), self._m_path(name))
        except Exception:
            return default
        return default if value is None else value

    async def is_open(self) -> bool:
        return bool(await self._get_field('is_open', False))

    async def set_open(self, is_open: bool) -> bool:
        if not await self.lobby_exists():
            return False
        await redis_client.json().set(self._lobby_key(), self._m_path('is_open'), bool(is_open))
        return True

    async def is_invited(self, user: models.User) -> bool:
        invited = await self._get_field('invited_users', [])
        return any(str(u.get("id")) == str(user.id) for u in invited)

    async def invite_user(self, user: models.User) -> bool:
        """True, если приглашение новое. Приглашение снимает бан: мастер передумал."""
        invited = await self._get_field('invited_users', [])
        if any(str(u.get("id")) == str(user.id) for u in invited):
            return False
        invited.append(scheme.User.model_validate(user).model_dump(mode="json"))
        await redis_client.json().set(self._lobby_key(), self._m_path('invited_users'), invited)
        await self._unban_user_id(user.id)
        return True

    async def uninvite_user(self, user_id: uuid.UUID) -> bool:
        """Снимает приглашение; если человек уже игрок — выгоняет как кик."""
        changed = False
        invited = await self._get_field('invited_users', [])
        rest = [u for u in invited if str(u.get("id")) != str(user_id)]
        if len(rest) != len(invited):
            await redis_client.json().set(self._lobby_key(), self._m_path('invited_users'), rest)
            changed = True

        users = await self._get_field('users', [])
        rest_users = [u for u in users if str(u.get("id")) != str(user_id)]
        if len(rest_users) != len(users):
            await redis_client.json().set(self._lobby_key(), self._m_path('users'), rest_users)
            changed = True

        for p in await self._get_field('players', []):
            if str((p.get("user") or {}).get("id")) == str(user_id):
                if await self.kick_player(uuid.UUID(str(p["id"]))):
                    changed = True
                break
        return changed

    async def _unban_user_id(self, user_id: uuid.UUID) -> None:
        banned = await self._get_field('banned_user_ids', [])
        rest = [b for b in banned if str(b) != str(user_id)]
        if len(rest) != len(banned):
            await redis_client.json().set(self._lobby_key(), self._m_path('banned_user_ids'), rest)

    async def kick_player(self, player_id: uuid.UUID):
        """Кик мастера должен держаться: выгнанный не возвращается реконнектом."""
        user_id = await self._user_id_of_player(player_id)
        removed = await self.remove_player(player_id)
        if removed and user_id:
            await self._ban_user_id(user_id)
        return removed

    async def _user_id_of_player(self, player_id: uuid.UUID) -> Optional[uuid.UUID]:
        players = await redis_client.json().get(
            self._lobby_key(),
            self._m_path('players')
        ) or []
        for p in players:
            if str(p.get("id")) == str(player_id):
                user = p.get("user") or {}
                return user.get("id")
        return None

    async def remove_player(self, player_id: uuid.UUID):
        players = await redis_client.json().get(
            self._lobby_key(),
            self._m_path('players')
        )
        before_len = len(players)
        players = [p for p in players if p["id"] != str(player_id)]
        if before_len == len(players):
            return False
        await redis_client.json().set(
            self._lobby_key(),
            self._m_path('players'),
            players
        )
        return True

    async def get_recipients(self) -> List[scheme.User]:
        res = []
        data = await redis_client.json().get(
            self._lobby_key(),
            self._m_path('master')
        )
        master = scheme.User(**data)
        res.append(master)
        users = await redis_client.json().get(
            self._lobby_key(),
            self._m_path('users')
        )
        res += [scheme.User(**data) for data in users]
        players = await redis_client.json().get(
            self._lobby_key(),
            self._m_path('players')
        )
        res += [scheme.Player(**data).user for data in players]
        return res
    
    async def is_master(self, user: models.User) -> bool:
        data = await redis_client.json().get(
            self._lobby_key(),
            self._m_path('master')
        )
        master = scheme.User(**data)
        return master.id == user.id

    async def is_user(self, user: models.User) -> bool:
        users = await redis_client.json().get(
            self._lobby_key(),
            self._m_path('users')
        )
        for data in users:
            u = scheme.User(**data)
            if u.id == user.id:
                return True
        return False

    async def is_player(self, user: models.User) -> bool:
        players = await redis_client.json().get(
            self._lobby_key(),
            self._m_path('players')
        )
        for data in players:
            p = scheme.Player(**data)
            if p.user.id == user.id:
                return True
        return False

    async def get_lobby(self) -> scheme.Lobby:
        data = await redis_client.json().get(self._lobby_key())
        return scheme.Lobby(**data)

    async def show_room(self, room_url: str, password: str) -> bool:
        """Запомнить, куда звать игроков. Отвечает, изменилось ли что-то."""
        lobby = await self.get_lobby()
        if (lobby.jitsi_room_url, lobby.jitsi_password) == (room_url, password):
            return False
        await redis_client.json().set(self._lobby_key(), self._m_path("jitsi_room_url"), room_url)
        await redis_client.json().set(self._lobby_key(), self._m_path("jitsi_password"), password)
        return True

    async def start_session(self) -> Optional[scheme.SessionRedirect]:
        lobby = await self.get_lobby()
        if len(lobby.players) == 0:
            return None

        if getattr(lobby, "campaign_id", None):
            from app.services.campaign_service import _load_campaign, create_campaign_session

            async for db in get_db():
                campaign = await _load_campaign(db, lobby.campaign_id)
                if not campaign:
                    return None
                has_carryover = bool(campaign.carryover_state) and campaign.current_step_index > 0
                if not has_carryover:
                    for player in lobby.players:
                        if not player.character_id or not player.is_ready:
                            return None
                else:
                    for player in lobby.players:
                        if not player.is_ready:
                            return None
                return await create_campaign_session(
                    db,
                    campaign=campaign,
                    lobby=lobby,
                    step_index=campaign.current_step_index,
                )

        for player in lobby.players:
            if not player.character_id or not player.is_ready:
                return None
        chosen = [str(p.character_id) for p in lobby.players]
        if len(set(chosen)) != len(chosen):
            return None

        return await session_manager.create_session(lobby)

    async def close_lobby(self, user: models.User) -> bool:
        if not await self.is_master(user):
            return False
        await self.delete_lobby()
        return True
        

    async def player_select_application_character(
        self,
        user: models.User,
        application_id: uuid.UUID,
    ) -> bool:
        app: models.CharacterApplication | None = None

        async for db in get_db():
            result = await db.execute(
                select(models.CharacterApplication)
                .where(
                    models.CharacterApplication.id == application_id,
                    models.CharacterApplication.user_id == user.id,
                    models.CharacterApplication.status == models.ApplicationStatus.approved,
                )
                .options(
                    selectinload(models.CharacterApplication.player_character)
                    .selectinload(models.PlayerCharacter.owned_item_links)
                    .selectinload(models.ItemOwnership.item),
                )
            )
            app = result.scalars().first()
            if not app:
                return False
            from app.services.application_entity_service import (
                character_dict_from_application,
                sync_application_character_from_application,
            )

            await sync_application_character_from_application(db, app)
            await db.commit()

        if not app or not app.player_character_id:
            return False

        # Проверяем совпадение системы
        scenario_data = await redis_client.json().get(
            self._lobby_key(), self._m_path('scenario')
        )
        if scenario_data:
            lobby_rule = scenario_data.get('rule_id_str')
            if lobby_rule and lobby_rule != app.rule_id_str:
                return False

        # Добавляем в imported_characters если ещё нет
        imported = await redis_client.json().get(
            self._lobby_key(), Path('.imported_characters')
        ) or []

        if not any(str(c.get('id')) == str(app.player_character_id) for c in imported):
            imported.append(character_dict_from_application(app))
            await redis_client.json().set(
                self._lobby_key(), Path('.imported_characters'), imported
            )

        # Пишем character_id игрока (player_character из заявки)
        return await self._assign_player_character(
            user,
            character_id=app.player_character_id,
            application_id=app.id,
        )

            
class LobbyManager:

    def __init__(self):
        self.managers = {}

    async def set_telegram_topic(self, lobby_id: str, topic_id: int) -> bool:
        return await self[lobby_id].set_telegram_topic(topic_id)

    def __getitem__(self, lobby_id: str) -> CurrentLobbyManager:
        if not lobby_id in self.managers:
            self.managers[lobby_id] = CurrentLobbyManager(lobby_id)
        return self.managers[lobby_id]
    
    @staticmethod
    def lobby_visible_to(lobby: scheme.Lobby, user_id: Optional[uuid.UUID]) -> bool:
        """Закрытое лобби видят только мастер, приглашённые и уже вошедшие."""
        if lobby.is_open:
            return True
        if user_id is None:
            return False
        if lobby.master and lobby.master.id == user_id:
            return True
        if any(u.id == user_id for u in (lobby.invited_users or [])):
            return True
        if any(u.id == user_id for u in (lobby.users or [])):
            return True
        return any(p.user and p.user.id == user_id for p in (lobby.players or []))

    async def user_lobby_has_scenario(self, user_id: uuid.UUID, scenario_id: uuid.UUID) -> bool:
        """Сценарий выбран в лобби, где человек мастер, приглашён или уже внутри."""
        async for key in redis_client.scan_iter(f'{LOBBY_KEY_PREFIX}:*'):
            data = await redis_client.json().get(key)
            if not data:
                continue
            try:
                lobby = scheme.Lobby(**data)
            except Exception:
                continue
            chosen = {lobby.launched_scenario_id, lobby.scenario.id if lobby.scenario else None}
            if scenario_id in chosen and self.lobby_visible_to(lobby.model_copy(update={"is_open": False}), user_id):
                return True
        return False

    async def list_lobbies(self, viewer_id: Optional[uuid.UUID] = None) -> List[scheme.LobbyPreview]:
        lobbies = []
        async for key in redis_client.scan_iter(f'{LOBBY_KEY_PREFIX}:*'):
            lobby_data = await redis_client.json().get(key)
            if not lobby_data:
                continue
            lobby = scheme.Lobby(**lobby_data)
            if not self.lobby_visible_to(lobby, viewer_id):
                continue
            lobbies.append(scheme.LobbyPreview.from_lobby(lobby, viewer_id))
        return lobbies

    async def create_lobby(self, lobby_data: scheme.LobbyCreate, current_user: models.User) -> scheme.Lobby:
        lobby_id = str(uuid.uuid4())
        #TODO lobby_data.master_id

        # Лобби всегда рождается закрытым: открывает его уже мастер, а приглашённых
        # и присутствие клиент задавать не может.
        payload = lobby_data.model_dump(
            mode="json",
            exclude={
                "is_open",
                "invited_users",
                "online_user_ids",
                "banned_user_ids",
                "telegram_topic_id",
                "telegram_chat_id",
                "telegram_thread_id",
            },
        )
        lobby = scheme.Lobby(
            id=lobby_id,
            master=scheme.User.model_validate(current_user),
            is_open=False,
            **payload,
        )
        await redis_client.json().set(
            f'{LOBBY_KEY_PREFIX}:{lobby_id}',
            Path.root_path(),
            lobby.model_dump(mode='json')
        )
        await self[lobby_id].touch()
        from app.services.bot_notify_service import schedule_lobby_created

        schedule_lobby_created(
            lobby_id=lobby.id,
            lobby_name=lobby.name,
            telegram_id=getattr(current_user, "telegram_id", None),
        )
        return lobby



manager = LobbyManager()
