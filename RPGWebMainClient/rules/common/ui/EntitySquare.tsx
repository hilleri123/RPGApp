'use client';

import React from 'react';
import { SquareTile } from '@/app/components/common/SquareTile';
import { characterLook, npcLook } from '@/app/components/common/squares/entityLook';

export type EntitySquareKind = 'character' | 'npc';

export interface EntitySquareProps {
  name: string;
  kind: EntitySquareKind;
  /** icon_url ?? img_url сущности; без него рисуется иконка по типу. */
  iconUrl?: string | null;
  /** Свой цвет сущности (цвет игрока персонажа): заливка; цвет типа уходит в рамку-орнамент. */
  color?: string | null;
  isEnemy?: boolean;
  isDead?: boolean;
  overlay?: React.ReactNode;
  showName?: boolean;
  className?: string;
  style?: React.CSSProperties;
}

/**
 * Квадрат сущности сцены для экранов правил: те же цвета/иконки/размеры, что у
 * CharacterDraggableSquare / NPCDraggableSquare, но без drag&drop и меню.
 */
export function EntitySquare({
  name,
  kind,
  iconUrl,
  color: ownColor,
  isEnemy = false,
  isDead = false,
  overlay,
  showName = true,
  className,
  style,
}: EntitySquareProps) {
  const look =
    kind === 'character'
      ? characterLook({ name, icon_url: iconUrl }, ownColor)
      : npcLook({ name, icon_url: iconUrl, tags: [isEnemy ? 'enemy' : '', isDead ? 'dead' : ''] });

  return (
    <SquareTile
      name={name}
      color={look.color}
      ornament={look.ornament}
      icon={look.icon}
      overlay={overlay}
      showName={showName}
      className={className}
      style={style}
    />
  );
}
