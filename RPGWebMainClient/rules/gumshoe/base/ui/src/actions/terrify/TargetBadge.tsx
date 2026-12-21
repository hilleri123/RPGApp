'use client';

import React from 'react';
import { EntitySquare } from '@/rules/common/ui';

/** Персонаж в ходе: квадрат с иконкой и цветом игрока, как на столе, и имя. */
export function TargetBadge({ action, characterId, name }: { action: any; characterId: string; name?: string }) {
  const id = String(characterId ?? '');
  const character = (action?.scene?.scene?.characters ?? []).find((c: any) => String(c?.id) === id);
  const player = (action?.scene?.players ?? []).find((p: any) => String(p?.character_id ?? '') === id);
  const label = name || character?.name || `Персонаж ${id.slice(0, 6)}`;
  return (
    <span className="flex min-w-0 items-center gap-2">
      <EntitySquare
        name={label}
        kind="character"
        iconUrl={character?.icon_url ?? character?.img_url ?? null}
        color={player?.color ?? null}
        showName={false}
        style={{ width: '2rem', height: '2rem' }}
      />
      <span className="truncate text-sm font-semibold text-white/80">{label}</span>
    </span>
  );
}
