'use client';

import { Draw, Stage, contextOf, poolOf, poolText, type StageProps } from '../ui';

export function RollStage({ action, submit }: StageProps) {
  const ctx = contextOf(action);
  const pool = poolText(poolOf(Number(ctx.base ?? 0), ctx.mods));
  return (
    <Stage title="Бросок действия" action={action}>
      <Draw label={`Бросить ${pool}`} hint="Рисунок определит бросок. Стресс спишется вместе с ним." onRoll={(seed) => submit({ canvas_seed: seed })} />
      <button
        type="button" className="self-start rounded border border-zinc-600 px-3 py-1.5 text-sm text-gray-200 hover:bg-zinc-800"
        onClick={() => submit({ choice: 'back' })}
      >
        Назад к кубикам
      </button>
    </Stage>
  );
}
