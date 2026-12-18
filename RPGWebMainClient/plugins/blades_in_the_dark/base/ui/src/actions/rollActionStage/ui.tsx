'use client';

import React, { useState } from 'react';
import { CanvasSeed, DiceRollDisplay, type DieColor } from '@/plugins/common/ui';
import { ACTION_RU, ATTR_RU, EFFECT_RU, POSITION_RU, groupOfAction, traumaLabel } from '../../i18n';
import type { SceneCharacterRef } from '../../types';

const RED = '#ef4444', YELLOW = '#eab308', GREEN = '#22c55e';

export const POSITIONS = [
  { id: 'controlled', title: POSITION_RU.controlled, color: GREEN, hint: 'Безопасно, меньше рисков.' },
  { id: 'risky', title: POSITION_RU.risky, color: YELLOW, hint: 'Обычный риск.' },
  { id: 'desperate', title: POSITION_RU.desperate, color: RED, hint: 'Высокий риск, тяжёлые последствия.' },
];

export const EFFECTS = [
  { id: 'limited', title: EFFECT_RU.limited, color: RED, hint: 'Получится меньше, чем хотелось.' },
  { id: 'standard', title: EFFECT_RU.standard, color: YELLOW, hint: 'Получится то, что задумано.' },
  { id: 'great', title: EFFECT_RU.great, color: GREEN, hint: 'Получится больше, чем задумано.' },
];

const OUTCOMES: Record<string, { label: string; color: DieColor }> = {
  bad: { label: 'Провал', color: 'bad' },
  mixed: { label: 'Успех с последствиями', color: 'mixed' },
  good: { label: 'Успех', color: 'good' },
  crit: { label: 'Критический успех', color: 'critical' },
};

const REASONS: Record<string, string> = { push: 'Особое усилие', assist: 'Помощь', resist: 'Сопротивление' };

export type StageProps = {
  user_id: string;
  action: any;
  value: any;
  patch: (p: any) => void;
  submit: (value: any) => void;
};

export const contextOf = (action: any) => action?.workflow?.context ?? {};
export const isGM = (action: any, user: string) => String(action?.participants?.gmUserId ?? '') === String(user);
export const charactersOf = (action: any): SceneCharacterRef[] => action?.scene?.scene?.characters ?? [];
export const ownerOf = (action: any, character: string): string => action?.scene?.links?.characterToUserId?.[character] ?? '';

export function Stage({ title, action, children }: { title: string; action?: any; children?: React.ReactNode }) {
  return (
    <div className="rounded border p-3 flex flex-col gap-3">
      <div className="font-medium">{title}</div>
      {action ? <Summary action={action} /> : null}
      {children}
    </div>
  );
}

export function Badge({ text, color }: { text: string; color: string }) {
  return (
    <span className="inline-flex items-center gap-1 rounded px-2 py-0.5 text-xs border" style={{ borderColor: color, color }}>
      <span className="inline-block w-2 h-2 rounded" style={{ background: color }} />
      {text}
    </span>
  );
}

export function Choice({
  title, color = '#a1a1aa', hint, chosen, disabled, onClick,
}: {
  title: React.ReactNode; color?: string; hint?: React.ReactNode; chosen: boolean; disabled?: boolean; onClick: () => void;
}) {
  return (
    <button
      type="button"
      aria-pressed={chosen}
      disabled={disabled}
      onClick={onClick}
      className="flex-1 min-w-32 text-left border-2 rounded px-3 py-2 transition-colors hover:bg-zinc-900/30 disabled:opacity-40"
      style={chosen
        ? { outline: `3px solid ${color}`, outlineOffset: 2, borderColor: color, background: 'rgba(255,255,255,0.04)' }
        : { borderColor: 'rgba(161,161,170,0.45)' }}
    >
      <div className="text-sm font-semibold" style={{ color }}>{title}</div>
      {hint ? <div className="mt-1 text-xs text-muted-foreground">{hint}</div> : null}
    </button>
  );
}

/** Рисунок и кнопка броска. */
export function Draw({ label, hint, onRoll }: { label: string; hint: string; onRoll: (seed: string) => void }) {
  const [seed, setSeed] = useState<string | null>(null);
  return (
    <>
      <CanvasSeed onChange={setSeed} hint={hint} />
      <button
        type="button"
        disabled={!seed}
        onClick={() => seed && onRoll(seed)}
        className="rounded border px-3 py-2 text-sm font-semibold border-sky-400/70 text-sky-200 hover:bg-sky-500/10 disabled:border-white/10 disabled:text-white/30 disabled:cursor-not-allowed"
      >
        {label}
      </button>
    </>
  );
}

/** Сколько кубиков: рейтинг и всё, что к нему добавили. */
export function poolOf(base: number, mods: any): number {
  return base + (mods?.push ? 1 : 0) + (mods?.devils_bargain ? 1 : 0) + (mods?.help_confirmed ? 1 : 0);
}

export const poolText = (pool: number) => (pool > 0 ? `${pool}к6, берём лучший` : '2к6, берём худший');

const dieColor = (n: number, best: boolean): DieColor => (!best ? 'neutral' : n === 6 ? 'good' : n >= 4 ? 'mixed' : 'bad');

export function RollResult({ action }: { action: any }) {
  const roll = contextOf(action).roll;
  if (!roll) return null;
  const outcome = OUTCOMES[roll.outcome];
  return (
    <DiceRollDisplay
      dice={roll.rolls ?? []}
      rollLabel={`Бросок: ${poolText(roll.pool)}`}
      canvasSeed={roll.canvas_seed}
      animKey={action?.id}
      interpreter={({ dice }) => ({
        dieColors: dice.map((n) => (roll.outcome === 'crit' && n === 6 ? 'critical' : dieColor(n, n === roll.best))),
        outcome: outcome ?? null,
      })}
    />
  );
}

export function ResistResult({ action }: { action: any }) {
  const resist = contextOf(action).resist;
  if (!resist) return null;
  const cost = Number(resist.stressCost ?? 0);
  const label = cost > 0 ? `Стресс +${cost}` : cost < 0 ? 'Стресс −1' : 'Без стресса';
  return (
    <DiceRollDisplay
      dice={resist.rolls ?? []}
      rollLabel={`Сопротивление, ${ATTR_RU[resist.attribute as keyof typeof ATTR_RU] ?? resist.attribute}: ${poolText(resist.pool)}`}
      canvasSeed={resist.canvas_seed}
      animKey={`${action?.id}-resist`}
      interpreter={({ dice }) => ({
        dieColors: dice.map((n) => (resist.crit && n === 6 ? 'critical' : dieColor(n, n === resist.best))),
        outcome: { label, color: cost > 2 ? 'bad' : cost > 0 ? 'mixed' : 'good' },
      })}
    />
  );
}

/** Что уже решено: действие, предмет, позиция, эффект, кубики, стресс. */
export function Summary({ action }: { action: any }) {
  const ctx = contextOf(action);
  const { mods = {}, position, effect } = ctx;
  const group = ctx.selectedAction ? groupOfAction(ctx.selectedAction) : undefined;
  const place = POSITIONS.find((p) => p.id === position);
  const reach = EFFECTS.find((e) => e.id === effect);
  const item = charactersOf(action)
    .find((c) => c.id === ctx.character_id)?.containers?.flatMap((box) => box?.items ?? []).find((it) => it.id === ctx.item_id);
  const extras = [
    mods.push && 'особое усилие',
    mods.devils_bargain && 'сделка с дьяволом',
    mods.help_confirmed && `помогает ${mods.helper_name}`,
  ].filter(Boolean);

  return (
    <div className="rounded border px-3 py-2 bg-zinc-950/30 flex flex-col gap-2 text-sm">
      <div className="flex items-center gap-2 flex-wrap">
        <span className="font-semibold text-white">{ctx.character_name}</span>
        <Badge
          text={`${ACTION_RU[ctx.selectedAction as keyof typeof ACTION_RU] ?? '—'} ${ctx.base ?? 0}`}
          color={group?.color ?? '#a1a1aa'}
        />
        {item ? <Badge text={`${item.name} (качество ${Number(item.data?.quality ?? 0)})`} color="#a78bfa" /> : null}
      </div>
      {place && reach ? (
        <div className="flex items-center gap-2 flex-wrap">
          <span className="text-muted-foreground">Позиция:</span> <Badge text={place.title} color={place.color} />
          <span className="text-muted-foreground">Эффект:</span> <Badge text={reach.title} color={reach.color} />
        </div>
      ) : null}
      {ctx.consequence_hint ? (
        <div><span className="text-muted-foreground">Чем грозит:</span> {ctx.consequence_hint}</div>
      ) : null}
      {extras.length ? <div className="text-muted-foreground">Кубики сверху: {extras.join(', ')}</div> : null}
      {(ctx.stressEvents ?? []).map((e: any, i: number) => (
        <div key={i} className="flex items-center gap-2 flex-wrap">
          <span className="text-muted-foreground">{REASONS[e.reason] ?? e.reason}, {e.character_name}:</span>
          <span>стресс {e.old} → {e.new}</span>
          {e.overflow ? <Badge text="Стресс заполнен" color="#f472b6" /> : null}
        </div>
      ))}
    </div>
  );
}

export const Traumas = ({ list }: { list: any[] }) => (
  <>
    {list.filter((t) => t.trauma).map((t) => (
      <div key={t.character_id} className="text-sm">
        {t.character_name} получает травму: <span className="font-semibold text-pink-300">{traumaLabel(t.trauma)}</span>
      </div>
    ))}
  </>
);
