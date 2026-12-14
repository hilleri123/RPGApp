"""Кошельки персонажей в сессии: начисления мастера, переводы и обмен."""

from __future__ import annotations

from typing import Optional, Tuple
from uuid import UUID

from app import models
from app.logger import logger
from app.services import wallet_service
from app.services.scenario_entities.common import with_db
from app.services.wallet_service import WalletError

from .container_manager import SessionContainerManager


class SessionWalletManager(SessionContainerManager):
    def _session_character_ids(self, inner) -> set[str]:
        return {str(c.id) for c in (inner.characters or [])}

    async def _wallet_op(self, user: models.User, fn) -> Tuple[bool, list[str]]:
        inner = await self.get_inner()
        scenario_id = inner.scenario_id

        async def run(db):
            currencies = await wallet_service.currencies_for_scenario(db, scenario_id)
            await fn(db, inner, currencies)
            await db.commit()

        try:
            await with_db(run)
        except WalletError as exc:
            logger.info("wallet op refused user=%s: %s", user.id, exc)
            return False, []
        self._mark_visibility_dirty()
        return True, ["characters"]

    async def wallet_adjust(self, user, character_id: UUID, currency: str, amount: int, reason: str):
        async def fn(db, inner, currencies):
            if not self._is_master_user(inner, user):
                raise WalletError("Только мастер")
            if str(character_id) not in self._session_character_ids(inner):
                raise WalletError("Персонаж не в сессии")
            wallet = await wallet_service.ensure_wallet(db, character_id)
            await wallet_service.adjust(
                db, wallet, currency=currency, amount=amount, reason=reason, user_id=user.id, currencies=currencies,
            )

        return await self._wallet_op(user, fn)

    async def wallet_transfer(
        self, user, to_character_id: UUID, currency: str, amount: int, reason: str,
        from_character_id: Optional[UUID] = None,
    ):
        async def fn(db, inner, currencies):
            in_session = self._session_character_ids(inner)
            source_id = from_character_id
            if not self._is_master_user(inner, user):
                mine = self._player_character_ids(inner, user)
                if not mine:
                    raise WalletError("У игрока нет персонажа")
                source_id = UUID(next(iter(mine)))
            if source_id is None or str(source_id) not in in_session or str(to_character_id) not in in_session:
                raise WalletError("Оба персонажа должны быть в сессии")
            source = await wallet_service.ensure_wallet(db, source_id)
            target = await wallet_service.ensure_wallet(db, to_character_id)
            await wallet_service.transfer(
                db, source, target, currency=currency, amount=amount, reason=reason,
                user_id=user.id, currencies=currencies,
            )

        return await self._wallet_op(user, fn)

    async def wallet_convert(
        self, user, from_currency: str, to_currency: str, amount: int,
        character_id: Optional[UUID] = None,
    ):
        async def fn(db, inner, currencies):
            target_id = character_id
            if not self._is_master_user(inner, user):
                mine = self._player_character_ids(inner, user)
                if not mine:
                    raise WalletError("У игрока нет персонажа")
                target_id = UUID(next(iter(mine)))
            if target_id is None or str(target_id) not in self._session_character_ids(inner):
                raise WalletError("Персонаж не в сессии")
            wallet = await wallet_service.ensure_wallet(db, target_id)
            await wallet_service.convert(
                db, wallet, from_currency=from_currency, to_currency=to_currency, amount=amount,
                user_id=user.id, currencies=currencies,
            )

        return await self._wallet_op(user, fn)
