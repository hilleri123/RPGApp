'use client';

import { useEffect, useMemo } from 'react';
import { ACTION_GROUPS } from '../../../types';
import { ACTION_RU, ATTR_RU } from '../../../i18n';
import { Choice, Stage, charactersOf, isGM, ownerOf, type StageProps } from '../ui';
import { EntityPicker } from '@/rules/common/ui';

export function ChooseActionStage({ user_id, action, value, patch }: StageProps) {
  const mine = useMemo(
    () => charactersOf(action).filter((c) => isGM(action, user_id) || ownerOf(action, c.id) === user_id),
    [action, user_id],
  );
  const hero = mine.find((c) => c.id === value?.character_id) ?? null;
  const items = (hero?.containers ?? []).flatMap((box) => box?.items ?? []);

  useEffect(() => {
    if (!hero && mine[0]) patch({ character_id: mine[0].id, item_id: null });
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [hero, mine]);

  if (!mine.length) return <Stage title="Действие">В этой сцене нет персонажа, за которого можно действовать.</Stage>;

  const select = 'w-full rounded px-3 py-2 text-sm text-white bg-gray-800 border border-gray-600 disabled:opacity-60';
  return (
    <Stage title="Что делает персонаж">
      <div className="flex flex-col gap-1 text-sm text-muted-foreground">
        Персонаж
        <EntityPicker
          action={action}
          kind="character"
          entities={mine}
          selectedId={hero?.id ?? null}
          allowNone={false}
          onSelect={(id) => id && patch({ character_id: id, item_id: null })}
        />
      </div>

      {ACTION_GROUPS.map((group) => (
        <div key={group.key} className="flex flex-col gap-1">
          <div className="text-xs" style={{ color: group.color }}>{ATTR_RU[group.key]}</div>
          <div className="flex flex-wrap gap-2">
            {group.actions.map((id) => (
              <Choice
                key={id}
                title={`${ACTION_RU[id]} ${Number(hero?.data?.actions?.[id] ?? 0)}`}
                color={group.color}
                chosen={value?.action === id}
                onClick={() => patch({ action: id })}
              />
            ))}
          </div>
        </div>
      ))}

      <label className="text-sm text-muted-foreground">
        Предмет, который помогает
        <select
          className={select}
          value={value?.item_id ?? ''}
          disabled={!items.length}
          onChange={(e) => patch({ item_id: e.target.value || null })}
        >
          <option value="">Без предмета</option>
          {items.map((it) => (
            <option key={it.id} value={it.id}>{it.name} (качество {Number(it.data?.quality ?? 0)})</option>
          ))}
        </select>
      </label>
    </Stage>
  );
}
