'use client';

import React, { useEffect, useMemo, useRef, useState } from 'react';
import type { DiceInterpreter } from '../../DiceRollDisplay';
import { DiceRollDisplay } from '../../DiceRollDisplay';
import { RollStageShell } from '@/app/components/roll/RollStageShell';
import type { ActionHandlerProps } from '@/app/rules/types';

const DECLARE_KEY = 'common.free_dice_roll.declare';
const ROLL_KEY = 'common.free_dice_roll.roll';
const RESULT_KEY = 'common.free_dice_roll.result';

const TERM_RE = /^(\d*)d(\d+)$/i;
const DIE_BUTTONS = [4, 6, 8, 10, 12, 20, 100];
const MAX_DICE = 100;

type DiceGroup = { count: number; sides: number };
type ParsedDice = { groups: DiceGroup[]; error: string | null };

/** Та же проверка, что у правил: сумма групп NdM, всего не больше 100 кубов. */
function parseDice(expr: string): ParsedDice {
  const text = (expr || '').replace(/\s+/g, '');
  if (!text) return { groups: [], error: 'Добавьте хотя бы один куб' };
  const groups: DiceGroup[] = [];
  for (const part of text.split('+')) {
    const m = TERM_RE.exec(part);
    if (!m) return { groups, error: `Не понял «${part || '+'}»: нужно NdM или их сумма, например 2d6+1d8` };
    const count = m[1] === '' ? 1 : Number(m[1]);
    const sides = Number(m[2]);
    if (count < 1 || count > MAX_DICE) return { groups, error: 'Число кубов должно быть от 1 до 100' };
    if (sides < 2 || sides > 1000) return { groups, error: 'Число граней должно быть от 2 до 1000' };
    groups.push({ count, sides });
  }
  if (groups.reduce((n, g) => n + g.count, 0) > MAX_DICE) return { groups, error: 'Всего кубов должно быть не больше 100' };
  return { groups, error: null };
}

function isValidExpression(expr: string): boolean {
  return parseDice(expr).error === null;
}

/** Одинаковые кубы складываются в одну группу: 1d6+1d6 → 2d6. Порядок — как добавляли. */
function formatGroups(groups: DiceGroup[]): string {
  const merged: DiceGroup[] = [];
  for (const g of groups) {
    const same = merged.find((x) => x.sides === g.sides);
    if (same) same.count += g.count;
    else merged.push({ ...g });
  }
  return merged.filter((g) => g.count > 0).map((g) => `${g.count}d${g.sides}`).join('+');
}

function withDie(expr: string, sides: number, delta: number): string {
  const { groups, error } = parseDice(expr);
  if (error && groups.length === 0 && expr.trim()) {
    return delta > 0 ? `${expr.trim()}+1d${sides}` : expr;
  }
  return formatGroups([...groups, { count: delta, sides }]);
}

const genericInterpreter: DiceInterpreter = ({ dice }) => ({
  dieColors: (dice ?? []).map(() => 'neutral' as const),
  outcome: null,
});

type FreeDiceCtx = {
  declaration?: string;
  expression?: string;
  actor_user_id?: string;
  roll?: { dice?: number[]; total?: number; roll_seed?: string; expression?: string };
};

export default function FreeDiceRollStage({
  action,
  value,
  onPatch,
  onSubmit,
  setSubmitEnabled,
  stageKey,
  readOnly,
  user_id,
}: ActionHandlerProps) {
  const wf = action?.workflow ?? {};
  const ctx = (wf.context ?? {}) as FreeDiceCtx;

  const effectiveStage = stageKey ?? String(wf.stageKey ?? DECLARE_KEY);

  if (effectiveStage === RESULT_KEY || wf.stageKey === RESULT_KEY) {
    return (
      <FreeDiceResultView
        ctx={ctx}
        userId={user_id}
        action={action}
        setSubmitEnabled={setSubmitEnabled}
      />
    );
  }

  if (effectiveStage === ROLL_KEY || wf.stageKey === ROLL_KEY) {
    return (
      <FreeDiceRollRollStage
        action={action}
        ctx={ctx}
        onPatch={onPatch}
        onSubmit={onSubmit}
        setSubmitEnabled={setSubmitEnabled}
        readOnly={readOnly}
      />
    );
  }

  return (
    <FreeDiceDeclareStage
      ctx={ctx}
      value={value}
      onPatch={onPatch}
      setSubmitEnabled={setSubmitEnabled}
      readOnly={readOnly}
    />
  );
}

function FreeDiceDeclareStage({
  ctx,
  value,
  onPatch,
  setSubmitEnabled,
  readOnly,
}: {
  ctx: FreeDiceCtx;
  value: Record<string, unknown>;
  onPatch?: (patch: Record<string, unknown>) => void;
  setSubmitEnabled: (e: boolean) => void;
  readOnly?: boolean;
}) {
  const declaration = String(value?.declaration ?? ctx.declaration ?? '');
  const expression = String(value?.expression ?? ctx.expression ?? '');
  const parsed = parseDice(expression);
  const totalDice = parsed.groups.reduce((n, g) => n + g.count, 0);

  useEffect(() => {
    onPatch?.({ declaration, expression });
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);

  useEffect(() => {
    setSubmitEnabled(isValidExpression(expression));
  }, [expression, setSubmitEnabled]);

  // Клики быстрее перерисовки не должны терять кубы: строка берётся из последней правки.
  const latest = useRef({ declaration, expression });
  latest.current = { declaration, expression };
  const sync = (patch: Record<string, unknown>) => {
    latest.current = { ...latest.current, ...patch } as typeof latest.current;
    onPatch?.(latest.current);
  };
  const addDie = (sides: number, delta: number) =>
    sync({ expression: withDie(latest.current.expression, sides, delta) });

  return (
    <div className="rounded border border-zinc-700 p-4 space-y-4">
      <div className="font-medium text-gray-100">Свободный бросок</div>
      <p className="text-xs text-gray-400">
        Опишите заявку и наберите кубы кнопками — одинаковые складываются. Строку можно править руками:
        NdM или их сумма, например 2d6+1d8. На следующем шаге нарисуйте seed и бросьте.
      </p>
      <label className="flex flex-col gap-1 text-xs text-gray-400">
        <span>Описание заявки</span>
        <textarea
          className="min-h-[4rem] rounded border border-zinc-700 bg-zinc-950/60 text-sm text-gray-100 px-2 py-1.5 resize-y"
          value={declaration}
          disabled={readOnly}
          placeholder="Что вы делаете и зачем бросаете кубы…"
          onChange={(e) => sync({ declaration: e.target.value })}
        />
      </label>
      <div className="flex flex-col gap-1.5 text-xs text-gray-400">
        <span>Кубы</span>
        <div className="flex flex-wrap gap-1.5">
          {DIE_BUTTONS.map((sides) => (
            <button
              key={sides}
              type="button"
              disabled={readOnly}
              title={`Добавить d${sides}`}
              onClick={() => addDie(sides, 1)}
              className="rounded border border-zinc-600 bg-zinc-900 px-2.5 py-1 font-mono text-sm text-gray-100 hover:border-violet-400 hover:text-violet-100 disabled:opacity-40"
            >
              d{sides}
            </button>
          ))}
          {expression.trim() ? (
            <button
              type="button"
              disabled={readOnly}
              onClick={() => sync({ expression: '', declaration })}
              className="rounded px-2 py-1 text-xs text-gray-500 hover:text-gray-200 disabled:opacity-40"
            >
              Сбросить
            </button>
          ) : null}
        </div>
        {parsed.error === null && parsed.groups.length > 0 ? (
          <div className="flex flex-wrap gap-1.5">
            {formatGroups(parsed.groups).split('+').map((term) => {
              const sides = Number(term.split(/d/i)[1]);
              return (
                <span key={term} className="inline-flex items-center gap-1 rounded-full border border-violet-500/40 bg-violet-500/10 px-2 py-0.5 font-mono text-violet-100">
                  {term}
                  <button
                    type="button"
                    disabled={readOnly}
                    title={`Убрать один d${sides}`}
                    onClick={() => addDie(sides, -1)}
                    className="text-violet-300/70 hover:text-white"
                  >
                    −
                  </button>
                </span>
              );
            })}
          </div>
        ) : null}
        <input
          className={`max-w-xs rounded border bg-zinc-950/60 text-sm font-mono text-gray-100 px-2 py-1.5 ${
            expression.trim() && parsed.error ? 'border-amber-500/70' : 'border-zinc-700'
          }`}
          value={expression}
          disabled={readOnly}
          placeholder="нажмите куб или впишите, например 2d6+1d8"
          onChange={(e) => sync({ expression: e.target.value })}
          onBlur={() => {
            // Приводим к виду «2d6+1d8», если строка верная.
            if (!parsed.error && parsed.groups.length) {
              const tidy = formatGroups(parsed.groups);
              if (tidy !== expression) sync({ expression: tidy, declaration });
            }
          }}
        />
        {parsed.error === null ? (
          <span className="text-emerald-300/80">
            {totalDice} {totalDice === 1 ? 'куб' : totalDice < 5 ? 'куба' : 'кубов'} · сумма от {totalDice} до{' '}
            {parsed.groups.reduce((n, g) => n + g.count * g.sides, 0)}
          </span>
        ) : expression.trim() ? (
          <span className="text-amber-400/90">{parsed.error}</span>
        ) : (
          <span className="text-gray-500">Кубы ещё не выбраны</span>
        )}
      </div>
    </div>
  );
}

function FreeDiceRollRollStage({
  action,
  ctx,
  onPatch,
  onSubmit,
  setSubmitEnabled,
  readOnly,
}: {
  action: ActionHandlerProps['action'];
  ctx: FreeDiceCtx;
  onPatch?: (patch: Record<string, unknown>) => void;
  onSubmit: (payload?: Record<string, unknown>) => void;
  setSubmitEnabled: (e: boolean) => void;
  readOnly?: boolean;
}) {
  const wf = action?.workflow ?? {};
  const rollSpec = (wf.stageData as { rollSpec?: { expression?: string } } | undefined)?.rollSpec ?? null;
  const expression = rollSpec?.expression ?? ctx.expression ?? '1d6';
  const roll = ctx.roll ?? {};
  const alreadyRolled = Array.isArray(roll.dice) && roll.dice.length > 0;

  const [seed, setSeed] = useState<string | null>(null);

  useEffect(() => {
    setSubmitEnabled(false);
  }, [setSubmitEnabled]);

  const summary = useMemo(() => {
    const decl = (ctx.declaration ?? '').trim();
    if (!decl && !expression) return null;
    return (
      <div className="rounded border border-white/10 bg-zinc-950/30 p-3 text-sm space-y-1">
        {decl ? (
          <div>
            <span className="text-white/40 text-xs uppercase">Заявка</span>
            <div className="text-gray-200 whitespace-pre-wrap">{decl}</div>
          </div>
        ) : null}
        <div className="font-mono text-violet-200">{expression}</div>
      </div>
    );
  }, [ctx.declaration, expression]);

  const handleSeedChange = (s: string | null) => {
    if (readOnly) return;
    setSeed(s);
    onPatch?.({ roll_seed: s });
    setSubmitEnabled(!!s && !alreadyRolled);
  };

  return (
    <RollStageShell
      title="Свободный бросок"
      summary={summary}
      rollSpec={rollSpec ?? { expression, interpreter: 'generic', layout: 'combined' }}
      interpreter={genericInterpreter}
      seed={seed}
      onSeedChange={handleSeedChange}
      onRoll={() => {
        if (!readOnly && seed && !alreadyRolled) {
          onSubmit({ roll_seed: seed });
        }
      }}
      rollDisabled={alreadyRolled || !!readOnly}
      rolled={
        alreadyRolled
          ? {
              dice: roll.dice ?? [],
              total: roll.total ?? 0,
              seed: roll.roll_seed ?? null,
            }
          : null
      }
      hint={`Нарисуйте seed и бросьте ${expression}`}
    />
  );
}

function FreeDiceResultView({
  ctx,
  userId,
  action,
  setSubmitEnabled,
}: {
  ctx: FreeDiceCtx;
  userId?: string;
  action: ActionHandlerProps['action'];
  setSubmitEnabled: (e: boolean) => void;
}) {
  const expression = ctx.roll?.expression ?? ctx.expression ?? '1d6';
  const dice = ctx.roll?.dice ?? [];
  const total = ctx.roll?.total ?? 0;
  const decl = (ctx.declaration ?? '').trim();

  const gmId = action?.participants?.gmUserId;
  const actorId = ctx.actor_user_id;
  const canClose =
    !!userId && (String(userId) === String(gmId) || String(userId) === String(actorId));

  useEffect(() => {
    setSubmitEnabled(canClose);
  }, [canClose, setSubmitEnabled]);

  return (
    <div className="rounded border border-zinc-700 p-4 space-y-4">
      <div className="font-medium text-gray-100">Результат свободного броска</div>
      {decl ? (
        <div className="rounded border border-white/10 bg-zinc-950/30 p-3 text-sm">
          <span className="text-white/40 text-xs uppercase">Заявка</span>
          <div className="text-gray-200 whitespace-pre-wrap mt-1">{decl}</div>
        </div>
      ) : null}
      <div className="font-mono text-sm text-violet-200">{expression}</div>
      <DiceRollDisplay
        dice={dice}
        total={total}
        interpreter={genericInterpreter}
        canvasSeed={ctx.roll?.roll_seed ?? null}
        animKey={`${dice.join(',')}:${total}`}
      />
      <div className="text-center text-2xl font-semibold text-white tabular-nums">
        Итого: {total}
      </div>
      <p className="text-xs text-gray-400 text-center">
        {canClose
          ? 'Нажмите Submit, чтобы закрыть результат для всех.'
          : 'Результат виден всем. Закрыть может инициатор или мастер.'}
      </p>
    </div>
  );
}
