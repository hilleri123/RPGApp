'use client';

import React from 'react';
import { EntitySquare } from '@/rules/common/ui';

/** Квадрат персонажа или NPC, как на столе: картинка или иконка, цвет игрока, враг или мёртв. */
export function EntitySquareOf({
  action,
  kind,
  entity,
  size = '2rem',
}: {
  action: any;
  kind: 'character' | 'npc';
  entity: any;
  size?: string;
}) {
  const id = String(entity?.id ?? '');
  const tags: string[] = Array.isArray(entity?.tags) ? entity.tags : [];
  const player =
    kind === 'character'
      ? (action?.scene?.players ?? []).find((p: any) => String(p?.character_id ?? '') === id)
      : null;
  return (
    <EntitySquare
      name={String(entity?.name ?? '')}
      kind={kind}
      iconUrl={entity?.icon_url ?? entity?.img_url ?? null}
      color={player?.color ?? null}
      isEnemy={kind === 'npc' && tags.includes('enemy')}
      isDead={kind === 'npc' && tags.includes('dead')}
      showName={false}
      className="shrink-0"
      style={{ width: size, height: size }}
    />
  );
}

/** Квадрат и имя рядом. Сущность ищется в сцене хода по id, если её не передали целиком. */
export function EntityBadge({
  action,
  kind,
  id,
  entity,
  name,
  size,
  nameClassName = 'truncate text-sm font-semibold text-white/80',
}: {
  action: any;
  kind: 'character' | 'npc';
  id?: string;
  entity?: any;
  name?: string;
  size?: string;
  nameClassName?: string;
}) {
  const list: any[] = (kind === 'character' ? action?.scene?.scene?.characters : action?.scene?.scene?.npcs) ?? [];
  const found = entity ?? list.find((e: any) => String(e?.id) === String(id ?? ''));
  const label =
    name || found?.name || (kind === 'character' ? 'Персонаж' : 'НПС') + (id ? ` ${String(id).slice(0, 6)}` : '');
  return (
    <span className="flex min-w-0 items-center gap-2">
      <EntitySquareOf action={action} kind={kind} entity={found ?? { id, name: label }} size={size} />
      <span className={nameClassName}>{label}</span>
    </span>
  );
}
