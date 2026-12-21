'use client';

import React from 'react';
import { SceneEntityLabel } from '@/rules/common/ui';

/** Сторона состязания: тот же квадрат, что на сцене. Никого — просто подпись. */
export function SideLabel({ action, side, fallback, nameClassName = 'truncate text-sm font-semibold' }: {
  action: any; side: any; fallback: string; nameClassName?: string;
}) {
  const name = String(side?.name ?? '').trim() || fallback;
  if (!side?.characterId && !side?.npcId) return <span className={nameClassName}>{name}</span>;
  return (
    <SceneEntityLabel
      action={action}
      kind={side?.characterId ? 'character' : 'npc'}
      id={side?.characterId || side?.npcId}
      name={name}
      nameClassName={nameClassName}
    />
  );
}
