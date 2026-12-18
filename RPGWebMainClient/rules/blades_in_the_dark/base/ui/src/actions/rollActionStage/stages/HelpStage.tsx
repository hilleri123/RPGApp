'use client';

import { Choice, Stage, contextOf, type StageProps } from '../ui';

export function HelpStage({ action, value, patch }: StageProps) {
  const ctx = contextOf(action);
  return (
    <Stage title={`${ctx.mods?.helper_name ?? 'Персонаж'} помогает?`} action={action}>
      <div className="flex flex-wrap gap-2">
        <Choice title="Помогаю" color="#34d399" hint="1 стресс за кубик товарищу" chosen={!!value?.accept_help} onClick={() => patch({ accept_help: true })} />
        <Choice title="Не помогаю" color="#f87171" chosen={value?.accept_help === false} onClick={() => patch({ accept_help: false })} />
      </div>
    </Stage>
  );
}
