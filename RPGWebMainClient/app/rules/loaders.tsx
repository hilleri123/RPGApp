'use client';

import React from 'react';
import dynamic from 'next/dynamic';

export const UI_LOADERS: Record<string, () => Promise<any>> = {
  gumshoe: () => import('@/rules/gumshoe/base/ui'),
  gumshoe_with_tasks: () => import('@/rules/gumshoe/with_tasks/ui'),
  ezoterrorists: () => import('@/rules/gumshoe/ezoterrorists/ui'),
  trail_of_cthulhu: () => import('@/rules/gumshoe/trail_of_cthulhu/ui'),

  everyone_is_john: () => import('@/rules/everyone_is_john/base/ui'),

  blades_in_the_dark: () => import('@/rules/blades_in_the_dark/base/ui'),

  pbta: () => import('@/rules/pbta/base/ui'),
  dungeon_world: () => import('@/rules/pbta/dungeon_world/base/ui'),
  // dnd5e: () => import('@/rules/dnd5e/ui'),
};