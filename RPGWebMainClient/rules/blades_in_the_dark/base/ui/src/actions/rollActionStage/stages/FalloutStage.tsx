'use client';

import { Choice, RollResult, Stage, type StageProps } from '../ui';

export function FalloutStage({ action, value, patch }: StageProps) {
  return (
    <Stage title="Последствия" action={action}>
      <RollResult action={action} />
      <div className="flex flex-wrap gap-2">
        <Choice title="Принять последствия" color="#34d399" chosen={value?.choice === 'accept'} onClick={() => patch({ choice: 'accept' })} />
        <Choice
          title="Сопротивляться" color="#f87171" hint="Стоит 6 стресса минус лучший кубик" chosen={value?.choice === 'resist'}
          onClick={() => patch({ choice: 'resist' })}
        />
      </div>
    </Stage>
  );
}
