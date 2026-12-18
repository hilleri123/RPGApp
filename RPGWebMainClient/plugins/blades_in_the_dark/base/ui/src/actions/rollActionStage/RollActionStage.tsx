'use client';

import { useEffect, type ComponentType } from 'react';
import type { ActionHandlerProps } from '@/app/plugins/pluginTypes';
import { contextOf, type StageProps } from './ui';
import { ChooseActionStage } from './stages/ChooseActionStage';
import { PositionStage, positionDraft } from './stages/PositionStage';
import { ModsStage } from './stages/ModsStage';
import { HelpStage } from './stages/HelpStage';
import { RollStage } from './stages/RollStage';
import { FalloutStage } from './stages/FalloutStage';
import { ResistStage } from './stages/ResistStage';
import { CompletedStage, WrapUpStage } from './stages/WrapUpStage';

const STAGES: Record<string, ComponentType<StageProps>> = {
  choose_action: ChooseActionStage,
  gm_set_position_effect: PositionStage,
  player_add_mods: ModsStage,
  assist_confirm: HelpStage,
  prerollconfirm: RollStage,
  mitigate: FalloutStage,
  resist: ResistStage,
  wrap_up: WrapUpStage,
};

/** С чего начинается черновик стадии. */
function draftOf(stage: string, action: any): Record<string, unknown> {
  const { mods = {} } = contextOf(action);
  switch (stage) {
    case 'gm_set_position_effect': return positionDraft;
    case 'player_add_mods': return { push: !!mods.push, devils_bargain: !!mods.devils_bargain, help: false };
    case 'assist_confirm': return { accept_help: true };
    case 'mitigate': return { choice: 'accept' };
    default: return {};
  }
}

// Здесь кнопка своя: бросок уходит вместе с рисунком.
const OWN_BUTTON = new Set(['prerollconfirm', 'resist']);

export default function RollActionStage({ user_id, action, value, onChange, onSubmit, setSubmitEnabled }: ActionHandlerProps) {
  const stage = String(action?.workflow?.stageKey ?? '');
  const initial = draftOf(stage, action);
  const draft = { ...initial, ...(value ?? {}) };
  // Бросок игрок видит сразу, но итог подводит мастер.
  const waiting = stage === 'wrap_up' && String(action?.participants?.gmUserId ?? '') !== String(user_id);
  const ready = !waiting && !OWN_BUTTON.has(stage) && (stage !== 'choose_action' || !!(draft as any).action);

  // Без списка зависимостей: окно само включает кнопку уже после первого прохода экрана.
  useEffect(() => setSubmitEnabled(ready));
  // Общая кнопка отправляет черновик окна, поэтому выбранное по умолчанию должно лежать в нём.
  useEffect(() => {
    if (Object.keys(initial).some((key) => value?.[key] === undefined)) onChange(draft);
  });

  const Screen = STAGES[stage];
  if (!Screen || waiting) return <CompletedStage action={action} waiting={waiting} />;
  return (
    <Screen
      user_id={String(user_id)} action={action} value={draft}
      patch={(p) => onChange({ ...draft, ...p })} submit={onSubmit}
    />
  );
}
