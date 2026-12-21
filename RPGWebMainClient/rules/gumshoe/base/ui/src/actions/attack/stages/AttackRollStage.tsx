// rules/gumshoe/attack/stages/AttackRollStage.tsx
'use client';
import React, { useEffect, useMemo, useState } from 'react';
import { Target } from 'lucide-react';
import { CanvasSeed, DiceInterpreter, DiceRollDisplay, SceneEntityLabel } from '@/rules/common/ui';

function asStr(x: any, fb = '') { return String(x ?? '').trim() || fb; }

export const targetName = (entry: any) => asStr(entry?.targetNpcName || entry?.targetCharacterName, '—');
/** Кто бьёт или по кому бьют — квадратом, как на сцене. */
export function AttackSide({ action, entry, side }: { action: any; entry: any; side: 'attacker' | 'target' }) {
  const npcId = side === 'target' ? entry?.targetNpcId : entry?.attackerNpcId;
  const charId = side === 'target' ? entry?.targetCharacterId : entry?.attackerCharacterId;
  const name = side === 'target' ? targetName(entry) : asStr(entry?.attackerCharacterName, '—');
  if (!npcId && !charId) return <span className="text-white/80">{name}</span>;
  return (
    <SceneEntityLabel
      action={action}
      kind={npcId ? 'npc' : 'character'}
      id={npcId || charId}
      name={name}
      nameClassName="truncate text-white/80"
    />
  );
}

export const weaponName = (entry: any) => asStr(entry?.weaponName || entry?.attackName, '—');

// Попал или нет, решают правила: у цели может быть своя сложность.
export const attackInterpreter = (entry: any): DiceInterpreter => ({ dice }) => {
  if (!dice.length) return { dieColors: [], outcome: null };
  const color = entry?.result_hit ? 'good' : 'bad';
  return {
    dieColors: [color],
    outcome: { label: entry?.result_hit ? 'Попадание' : 'Промах', color, effect: entry?.result_text || '' },
  };
};

export function AttackRollStage({ user_id, action, value, patch, onSubmit, setSubmitEnabled }: any) {
  const wf: any  = action?.workflow ?? {};
  const ctx      = wf?.context ?? {};
  const entry    = ctx?.entry ?? {};

  const [seed, setSeed] = useState<string | null>(null);

  useEffect(() => {
    setSubmitEnabled(false);
  }, []);

  const handleSeedChange = (s: string | null) => {
    setSeed(s);
    patch({ canvas_seed: s });
    setSubmitEnabled(!!s);
  };

  const handleSubmit = () => {
    if (!seed) return;
    onSubmit({ canvas_seed: seed });
  };

  const dice: number[] = Array.isArray(entry.dice) ? entry.dice : [];

  return (
    <div className="rounded border p-3 flex flex-col gap-3">
      <div className="font-medium flex items-center gap-2">
        <Target className="w-4 h-4 text-red-400" />
        Бросок на атаку
      </div>

      {/* Контекст */}
      <div className="rounded border px-3 py-2 bg-zinc-950/30 text-sm space-y-0.5">
        <div>
          <span className="flex items-center gap-2">Цель: <AttackSide action={action} entry={entry} side="target" /></span>
        </div>
        <div>
          Оружие:{' '}
          <span className="text-white/80">
            {weaponName(entry)} ({entry.weaponMode || '—'})
          </span>
        </div>
      </div>

      {/* Если броска ещё не было — рисуем seed */}
      {!dice.length ? (
        <>
          <CanvasSeed
            onChange={handleSeedChange}
            hint="Нарисуй, как ты атакуешь — рисунок определит бросок d6."
          />
          <button
            type="button"
            disabled={!seed}
            onClick={handleSubmit}
            className={`
              rounded border px-3 py-2 text-sm font-semibold
              ${seed
                ? 'border-red-400/70 text-red-200 hover:bg-red-500/10'
                : 'border-white/10 text-white/30 cursor-not-allowed'}
            `}
          >
            Бросить d6
          </button>
        </>
      ) : (
        <DiceRollDisplay
          dice={dice}
          total={dice[0]}
          rollLabel="Атака: 1d6"
          interpreter={attackInterpreter(entry)}
        />
      )}
    </div>
  );
}
