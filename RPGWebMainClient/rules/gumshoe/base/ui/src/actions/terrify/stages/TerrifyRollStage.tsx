'use client';

import React, { useEffect, useState } from 'react';
import { Dices } from 'lucide-react';
import { CanvasSeed } from '@/rules/common/ui/CanvasSeed';
import { TargetBadge } from '../TargetBadge';

export function TerrifyRollStage({ user_id, action, value, onSubmit, setSubmitEnabled }: any) {
  const wf = action?.workflow ?? {};
  const ctx = wf?.context ?? {};
  const targets: any[] = ctx?.targets ?? [];
  const participants = action?.participants ?? {};
  const isGm = String(participants?.gmUserId ?? '') === String(user_id);

  const hasRolled = (t: any) => Boolean(t.dice?.length);
  const isMine = (t: any) => String(t.userId ?? '') === String(user_id);
  // Мастер видит всех, а бросает за персонажей без игрока.
  const shown = targets.filter((t: any) => isGm || isMine(t));
  const pending = targets.filter((t: any) => isMine(t) && !hasRolled(t));

  const [seeds, setSeeds] = useState<Record<string, string | null>>(() => {
    const init: Record<string, string | null> = {};
    for (const t of pending) init[t.characterId] = null;
    return init;
  });

  const [spentStability, setSpentStability] = useState<Record<string, number>>(() => {
    const init: Record<string, number> = {};
    for (const t of pending) init[t.characterId] = 0;
    return init;
  });

  useEffect(() => {
    setSubmitEnabled(pending.length > 0);
  }, [pending.length, setSubmitEnabled]);

  const handleSpend = (charId: string, max: number, v: number) => {
    const next = Math.max(0, Math.min(max, Number.isFinite(v) ? v : 0));
    setSpentStability((prev) => ({ ...prev, [charId]: next }));
  };

  const handleSubmit = () => {
    if (!pending.length) return;

    const seedsOut = Object.fromEntries(
      pending.map((t: any) => [t.characterId, seeds[t.characterId] || '']),
    );
    const needsStock = Object.values(seedsOut).some((value) => !value);
    onSubmit({
      user_id,
      seeds: seedsOut,
      spentStability,
      ...(needsStock ? { usePreparedSeed: true } : {}),
    });
  };

  return (
    <div className="rounded border p-3 flex flex-col gap-3">
      <div className="font-medium flex items-center gap-2">
        <Dices className="w-4 h-4 text-purple-400" />
        Terrify — броски
        <span className="text-xs text-white/40 font-normal">нужно {ctx?.threshold ?? 4} или больше</span>
      </div>

      <div className="flex flex-col gap-3">
        {shown.map((t: any) => {
          const charId = t.characterId;
          const name = t.name || `Персонаж ${charId.slice(0, 6)}`;

          if (!pending.includes(t)) {
            return (
              <div key={charId} className="rounded border border-white/10 p-3 flex flex-col">
                <TargetBadge action={action} characterId={charId} name={name} />
                <span className="text-xs text-white/40">{hasRolled(t) ? 'уже кинул' : 'ещё не кинул'}</span>
              </div>
            );
          }

          const character = (action?.scene?.scene?.characters || []).find((c: any) => c.id === charId);
          const stability = Math.max(0, character?.data?.skills?.["stability"] ?? 0);

          return (
            <div key={charId} className="rounded border border-white/10 p-3 flex flex-col gap-3">
              <div className="flex items-center justify-between">
                <TargetBadge action={action} characterId={charId} name={name} />
                <span className="text-xs text-white/40">stability: {stability}</span>
              </div>

              <div className="flex items-center gap-2 flex-wrap">
                <label className="text-xs text-white/40">Тратить stability:</label>
                <input
                  type="number"
                  min={0}
                  max={stability}
                  value={spentStability[charId] ?? 0}
                  onChange={(e) => handleSpend(charId, stability, Number(e.target.value))}
                  className="w-24 rounded border border-white/10 bg-transparent px-2 py-1 text-sm outline-none"
                />
                <span className="text-xs text-white/40">из {stability}</span>
              </div>

              <CanvasSeed
                onChange={(seed) => setSeeds((prev) => ({ ...prev, [charId]: seed }))}
                hint="Нарисуй seed."
              />
            </div>
          );
        })}
      </div>

      {pending.length > 0 && (
        <button
          type="button"
          onClick={handleSubmit}
          className="rounded border border-purple-400/70 px-3 py-2 text-sm font-semibold text-purple-200 hover:bg-purple-500/10"
        >
          Подтвердить
        </button>
      )}
    </div>
  );
}
