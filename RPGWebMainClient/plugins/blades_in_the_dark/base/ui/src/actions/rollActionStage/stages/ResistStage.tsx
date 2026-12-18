'use client';

import { ACTION_GROUPS } from '../../../types';
import { ATTR_RU } from '../../../i18n';
import { Choice, Draw, RollResult, Stage, charactersOf, contextOf, poolText, type StageProps } from '../ui';

const WHEN = {
  insight: 'От обмана и того, что надо заметить',
  prowess: 'От ударов, падений, погони',
  resolve: 'От страха, давления, чар',
};

export function ResistStage({ action, value, patch, submit }: StageProps) {
  const ratings = charactersOf(action).find((c) => c.id === contextOf(action).character_id)?.data?.actions ?? {};
  const pool = (attribute: string) =>
    (ACTION_GROUPS.find((g) => g.key === attribute)?.actions ?? []).filter((id) => Number(ratings[id] ?? 0) > 0).length;
  const attribute: string | undefined = value?.attribute;

  return (
    <Stage title="Сопротивление" action={action}>
      <RollResult action={action} />
      <div className="flex flex-wrap gap-2">
        {ACTION_GROUPS.map((g) => (
          <Choice
            key={g.key} title={`${ATTR_RU[g.key]} ${pool(g.key)}к`} color={g.color} hint={WHEN[g.key]}
            chosen={attribute === g.key} onClick={() => patch({ attribute: g.key })}
          />
        ))}
      </div>
      {attribute ? (
        <Draw
          label={`Бросить ${poolText(pool(attribute))}`}
          hint="Чем выше лучший кубик, тем меньше стресса."
          onRoll={(seed) => submit({ attribute, canvas_seed: seed })}
        />
      ) : null}
      <button
        type="button" className="self-start rounded border border-zinc-600 px-3 py-1.5 text-sm text-gray-200 hover:bg-zinc-800"
        onClick={() => submit({ choice: 'accept' })}
      >
        Всё-таки принять последствия
      </button>
    </Stage>
  );
}
