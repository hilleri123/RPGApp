'use client';

import React, { useEffect, useState } from 'react';
import { CanvasSeed, SceneEntityLabel, sceneKindOf } from '@/rules/common/ui';

export function RollInitiativeTieCanvasStage({ user_id, action, onSubmit, setSubmitEnabled }: any) {
  const ctx = action?.workflow?.context ?? {};
  const order: any[] = Array.isArray(ctx.order) ? ctx.order : [];
  const tied = new Set<string>(ctx.tieEntityIds ?? []);
  const current = order[ctx.currentIndex] ?? null;

  // За голос без игрока бросает мастер.
  const owner = current?.ownerUserId || action?.participants?.gmUserId;
  const isMyTurn = !!current && String(owner) === String(user_id);

  const [seed, setSeed] = useState<string | null>(null);
  // Без списка зависимостей: окно само включает кнопку уже после первого прохода экрана.
  useEffect(() => setSubmitEnabled?.(false));

  return (
    <div className="rounded border p-3 flex flex-col gap-3">
      <div className="font-medium">Ничья в ставках: решает d20</div>

      <div className="rounded border px-3 py-2 bg-zinc-950/30 space-y-1">
        {order.filter((e) => tied.has(e.entityId)).map((e) => {
          const turn = e.entityId === current?.entityId;
          return (
            <div key={e.entityId} className="flex items-center gap-2 text-xs">
              <span className={e.tieRolled ? 'text-green-400' : turn ? 'text-yellow-400' : 'text-white/40'}>
                {e.tieRolled ? '✓' : turn ? '✏️' : '○'}
              </span>
              <SceneEntityLabel action={action} kind={sceneKindOf(action, e.entityId)} id={e.entityId} name={e.name} nameClassName={turn ? 'truncate text-white font-semibold' : 'truncate text-white/60'} />
              {e.tieRolled ? <span className="text-green-400/80 tabular-nums">{e.tieResult}</span> : null}
            </div>
          );
        })}
      </div>

      {isMyTurn ? (
        <>
          <CanvasSeed key={current.entityId} onChange={setSeed} hint={`Бросает ${current.name}: рисунок определит d20.`} />
          <button
            type="button"
            disabled={!seed}
            onClick={() => seed && onSubmit({ canvas_seed: seed })}
            className="rounded border px-3 py-2 text-sm font-semibold border-sky-400/70 text-sky-200 hover:bg-sky-500/10 disabled:border-white/10 disabled:text-white/30"
          >
            Бросить d20
          </button>
        </>
      ) : (
        <div className="text-sm text-white/70">
          Ждём, пока бросит <span className="text-white font-semibold">{current?.name ?? '—'}</span>…
        </div>
      )}
    </div>
  );
}
