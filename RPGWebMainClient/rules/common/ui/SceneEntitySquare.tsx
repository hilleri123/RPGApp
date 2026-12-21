'use client';

import React from 'react';
import { SquareTile } from '@/app/components/common/SquareTile';
import { characterLook, npcLook } from '@/app/components/common/squares/entityLook';

export type SceneEntityKind = 'character' | 'npc';

/** Персонаж или NPC из сцены хода по id. Нет в сцене — null. */
export function findSceneEntity(action: any, kind: SceneEntityKind, id: unknown): any | null {
  const key = String(id ?? '');
  if (!key) return null;
  const scene = action?.scene?.scene ?? {};
  const pools: any[][] =
    kind === 'character'
      ? [scene.characters ?? []]
      : [scene.npcs ?? [], scene.public?.npcs ?? [], scene.private?.npcs ?? []];
  for (const pool of pools) {
    const found = (pool ?? []).find((e: any) => String(e?.id ?? '') === key);
    if (found) return found;
  }
  return null;
}

/** Персонаж это или NPC — по тому, где id нашёлся в сцене хода. */
export function sceneKindOf(action: any, id: unknown): SceneEntityKind {
  return findSceneEntity(action, 'npc', id) && !findSceneEntity(action, 'character', id) ? 'npc' : 'character';
}

/** Цвет игрока, который ведёт персонажа. */
export function playerColorOf(action: any, characterId: unknown): string | null {
  const key = String(characterId ?? '');
  const player = (action?.scene?.players ?? []).find((p: any) => String(p?.character_id ?? '') === key);
  return player?.color ?? null;
}

type SquareProps = {
  action: any;
  kind: SceneEntityKind;
  /** Сущность целиком (если уже есть под рукой) или её id — тогда она ищется в сцене хода. */
  entity?: any;
  id?: unknown;
  /** Имя, если в сцене сущности нет. */
  name?: string;
  showName?: boolean;
  overlay?: React.ReactNode;
  className?: string;
  style?: React.CSSProperties;
};

/**
 * Квадрат персонажа или NPC в экране правил — тот же, что на сцене (CharacterDraggableSquare,
 * NPCDraggableSquare): цвет игрока или цвет по тегам NPC, своя иконка или значок типа.
 */
export function SceneEntitySquare({ action, kind, entity, id, name, showName = true, overlay, className, style }: SquareProps) {
  const found = entity ?? findSceneEntity(action, kind, id) ?? { id, name: name ?? '' };
  const label = String(name || found?.name || (kind === 'character' ? 'Персонаж' : 'НПС'));
  const look =
    kind === 'character'
      ? characterLook({ ...found, name: label }, playerColorOf(action, found?.id ?? id))
      : npcLook({ ...found, name: label });
  return (
    <SquareTile
      name={label}
      title={label}
      color={look.color}
      ornament={look.ornament}
      icon={look.icon}
      overlay={overlay}
      showName={showName}
      className={`shrink-0 ${className ?? ''}`}
      style={style}
    />
  );
}

/** Квадрат и полное имя рядом; справа от имени — что угодно (навыки, урон, бейдж). */
export function SceneEntityLabel({
  children,
  nameClassName = 'truncate text-sm font-semibold',
  className = '',
  ...square
}: SquareProps & { children?: React.ReactNode; nameClassName?: string }) {
  const found = square.entity ?? findSceneEntity(square.action, square.kind, square.id);
  const label = String(square.name || found?.name || (square.kind === 'character' ? 'Персонаж' : 'НПС'));
  return (
    <span className={`flex min-w-0 items-center gap-2 ${className}`}>
      <SceneEntitySquare {...square} entity={found ?? square.entity} name={label} showName={false} />
      <span className="flex min-w-0 flex-col">
        <span className={nameClassName}>{label}</span>
        {children}
      </span>
    </span>
  );
}

/**
 * Выбор персонажа или NPC квадратами сцены вместо выпадающего списка.
 * Повторный клик по выбранному снимает выбор (если allowNone).
 */
export function EntityPicker({
  action,
  kind,
  entities,
  selectedId,
  onSelect,
  allowNone = true,
  disabled = false,
  empty = 'Никого нет',
}: {
  action: any;
  kind: SceneEntityKind;
  entities: any[];
  selectedId?: string | null;
  onSelect: (id: string | null) => void;
  allowNone?: boolean;
  disabled?: boolean;
  empty?: string;
}) {
  if (!entities?.length) return <div className="text-xs text-white/40">{empty}</div>;
  return (
    <div className="flex flex-wrap gap-2">
      {entities.map((e: any) => {
        const id = String(e?.id ?? '');
        const active = !!selectedId && String(selectedId) === id;
        return (
          <button
            key={id}
            type="button"
            disabled={disabled}
            onClick={() => onSelect(active && allowNone ? null : id)}
            className={`rounded-lg transition disabled:opacity-40 ${active ? 'ring-2 ring-cyan-400' : 'opacity-80 hover:opacity-100'}`}
          >
            <SceneEntitySquare action={action} kind={kind} entity={e} />
          </button>
        );
      })}
    </div>
  );
}
