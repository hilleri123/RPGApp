'use client';

import { Choice, Stage, charactersOf, contextOf, poolOf, poolText, type StageProps } from '../ui';
import { EntityPicker } from '@/rules/common/ui';

export function ModsStage({ action, value, patch, submit }: StageProps) {
  const ctx = contextOf(action);
  const helpers = charactersOf(action).filter((c) => c.id !== ctx.character_id);
  const pool = poolOf(Number(ctx.base ?? 0), { ...value, help_confirmed: value?.help });

  return (
    <Stage title="Добавить кубики" action={action}>
      {ctx.mods?.declined_by ? (
        <div className="text-sm text-amber-300">{ctx.mods.declined_by} не помогает. Решите, что взять вместо этого.</div>
      ) : null}
      <div className="flex flex-wrap gap-2">
        <Choice
          title="Особое усилие +1к" color="#34d399" hint="Стоит 2 стресса" chosen={!!value?.push}
          onClick={() => patch({ push: !value?.push, devils_bargain: false })}
        />
        <Choice
          title="Сделка с дьяволом +1к" color="#f472b6" hint="О цене договоритесь с мастером" chosen={!!value?.devils_bargain}
          onClick={() => patch({ devils_bargain: !value?.devils_bargain, push: false })}
        />
        <Choice
          title="Помощь товарища +1к" color="#60a5fa" hint="Помощнику это стоит 1 стресса" chosen={!!value?.help} disabled={!helpers.length}
          onClick={() => patch({ help: !value?.help, helper_character_id: value?.helper_character_id ?? helpers[0]?.id })}
        />
      </div>
      {value?.help ? (
        <EntityPicker
          action={action}
          kind="character"
          entities={helpers}
          selectedId={value?.helper_character_id ?? null}
          allowNone={false}
          onSelect={(id) => id && patch({ helper_character_id: id })}
        />
      ) : null}
      <div className="text-sm">Бросок: <span className="font-semibold text-white">{poolText(pool)}</span></div>
      <button
        type="button" className="self-start rounded border border-zinc-600 px-3 py-1.5 text-sm text-gray-200 hover:bg-zinc-800"
        onClick={() => submit({ choice: 'back' })}
      >
        Взяться за другое
      </button>
    </Stage>
  );
}
