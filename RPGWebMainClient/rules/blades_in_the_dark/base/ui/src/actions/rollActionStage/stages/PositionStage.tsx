'use client';

import { Input } from '@/components/ui/input';
import { Choice, EFFECTS, POSITIONS, Stage, type StageProps } from '../ui';

export const positionDraft = { position: 'risky', effect: 'standard', consequence_hint: '' };

export function PositionStage({ action, value, patch }: StageProps) {
  const row = (field: 'position' | 'effect', title: string, options: typeof POSITIONS) => (
    <div className="flex flex-col gap-1">
      <div className="text-sm text-muted-foreground">{title}</div>
      <div className="flex flex-wrap gap-2">
        {options.map((o) => (
          <Choice key={o.id} title={o.title} color={o.color} hint={o.hint} chosen={value?.[field] === o.id} onClick={() => patch({ [field]: o.id })} />
        ))}
      </div>
    </div>
  );
  return (
    <Stage title="Позиция и эффект" action={action}>
      {row('position', 'Насколько это опасно', POSITIONS)}
      {row('effect', 'Чего можно добиться', EFFECTS)}
      <label className="text-sm text-muted-foreground">
        Чем грозит неудача (необязательно)
        <Input value={value?.consequence_hint ?? ''} onChange={(e) => patch({ consequence_hint: e.target.value })} />
      </label>
    </Stage>
  );
}
