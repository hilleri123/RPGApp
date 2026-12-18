'use client';

import React, { useEffect, useState } from 'react';
import { CanvasSeed } from '@/plugins/common/ui';

/** Сколько кубиков бросать. То же число считают правила. */
export function diceOf(entry: any): number {
  return entry?.gm_dice_override ?? 3 + (entry?.has_profession ? 4 : 0) + 2 * (entry?.spend_tokens ?? 0);
}

export function ActionCanvasStage({ action, onSubmit, setSubmitEnabled }: any) {
  const entry = action?.workflow?.context?.entry ?? {};
  const dice = `${diceOf(entry)}d6`;

  const [seed, setSeed] = useState<string | null>(null);
  // Без списка зависимостей: окно само включает кнопку уже после первого прохода экрана.
  useEffect(() => setSubmitEnabled(false));

  return (
    <div className="rounded border p-3 flex flex-col gap-3">
      <div className="font-medium">Бросок действия</div>
      {entry.gm_comment ? <div className="text-sm text-white/70 italic">Мастер: «{entry.gm_comment}»</div> : null}
      <CanvasSeed onChange={setSeed} hint={`Рисунок определит бросок ${dice}. Нужна хоть одна шестёрка.`} />
      <button
        type="button"
        disabled={!seed}
        onClick={() => seed && onSubmit({ canvas_seed: seed })}
        className="rounded border px-3 py-2 text-sm font-semibold border-sky-400/70 text-sky-200 hover:bg-sky-500/10 disabled:border-white/10 disabled:text-white/30"
      >
        Бросить {dice}
      </button>
    </div>
  );
}
