'use client';

import React from 'react';
import { EntityBadge } from '../../shared/EntityBadge';

/** Персонаж в ходе: квадрат с иконкой и цветом игрока, как на столе, и имя. */
export function TargetBadge({ action, characterId, name }: { action: any; characterId: string; name?: string }) {
  return <EntityBadge action={action} kind="character" id={String(characterId ?? '')} name={name} />;
}
