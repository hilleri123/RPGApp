'use client';

import React from 'react';
import { SceneEntityLabel } from '@/rules/common/ui';

/** Персонаж в ходе: тот же квадрат, что на сцене, и имя. */
export function TargetBadge({ action, characterId, name }: { action: any; characterId: string; name?: string }) {
  return <SceneEntityLabel action={action} kind="character" id={String(characterId ?? '')} name={name} />;
}
