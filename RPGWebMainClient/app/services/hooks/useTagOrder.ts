import { useMemo, useRef, useState } from 'react';
import { useScenarioTagsStore } from '@/app/services/stores/scenarioTags';
import { isKindTag } from '@/app/lib/locationKinds';

/**
 * Порядок списка по тегам. Объекты с тегом текущей игры всегда вверху, остальные
 * остаются ниже в прежнем порядке. С включённым `byTag` список собран по тегам.
 */
export function useTagOrder<T>(rows: T[], getTags: (row: T) => string[] | null | undefined) {
  const [byTag, setByTag] = useState(false);
  const pool = useScenarioTagsStore((s) => s.pool);
  const gameTags = useScenarioTagsStore((s) => s.gameTags);
  const tagsOf = useRef(getTags);
  tagsOf.current = getTags;

  const ordered = useMemo(() => {
    if (!byTag && !gameTags.length) return rows;
    const labels = new Map(pool.map((t) => [t.key, t.label || t.key]));
    const keyed = rows.map((row, index) => {
      const tags = (tagsOf.current(row) ?? []).map(String);
      const names = tags.filter((t) => !isKindTag(t)).map((t) => labels.get(t) ?? t);
      return {
        row,
        index,
        mine: gameTags.length > 0 && gameTags.some((t) => tags.includes(t)),
        // Подписанные теги из пула важнее служебных вроде enemy.
        name: byTag ? (tags.filter((t) => labels.has(t)).map((t) => labels.get(t)!).sort()[0] ?? names.sort()[0] ?? '') : '',
      };
    });
    keyed.sort((a, b) => {
      if (a.mine !== b.mine) return a.mine ? -1 : 1;
      if (a.name !== b.name) {
        if (!a.name || !b.name) return a.name ? -1 : 1;
        return a.name.localeCompare(b.name, 'ru');
      }
      return a.index - b.index;
    });
    return keyed.map((x) => x.row);
  }, [rows, byTag, pool, gameTags]);

  return { rows: ordered, byTag, setByTag };
}
