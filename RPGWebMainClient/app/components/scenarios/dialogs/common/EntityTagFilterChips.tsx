'use client';

import { useMemo } from 'react';
import { displayTagLabel } from '@/app/lib/locationKinds';
import { useScenarioTagsStore } from '@/app/services/stores/scenarioTags';

export type EntityTagOption = { key: string; label?: string };

function toggleTag(value: string[], key: string): string[] {
  return value.includes(key) ? value.filter((t) => t !== key) : [...value, key];
}

export function collectTagKeysFromItems(
  items: Array<{ tags?: string[] | null } | null | undefined>,
  extra?: string[],
): string[] {
  const set = new Set<string>();
  for (const t of extra ?? []) {
    const k = String(t || '').trim();
    if (k) set.add(k);
  }
  for (const it of items) {
    for (const t of it?.tags ?? []) {
      const k = String(t || '').trim();
      if (k) set.add(k);
    }
  }
  return Array.from(set).sort((a, b) => a.localeCompare(b));
}

export function entityHasAllTags(
  itemTags: string[] | null | undefined,
  activeTags: string[],
): boolean {
  if (!activeTags.length) return true;
  const set = new Set((itemTags ?? []).map(String));
  return activeTags.every((t) => set.has(t));
}

export function EntityTagFilterChips({
  options,
  value,
  onChange,
  size = 'xs',
  byTag,
  onByTagChange,
}: {
  options: Array<string | EntityTagOption>;
  value: string[];
  onChange: (next: string[]) => void;
  size?: 'sm' | 'xs';
  /** Переключатель сортировки «по тегу», если список её умеет (см. useTagOrder). */
  byTag?: boolean;
  onByTagChange?: (next: boolean) => void;
}) {
  const pool = useScenarioTagsStore((s) => s.pool);
  const gameTags = useScenarioTagsStore((s) => s.gameTags);
  const normalized = useMemo(() => {
    const labels = new Map(pool.map((t) => [t.key, t.label]));
    const rows = options
      .map((o) => (typeof o === 'string' ? { key: o, label: '' } : { key: o.key, label: o.label ?? '' }))
      .filter((o) => o.key)
      .map((o) => ({ key: o.key, label: o.label || labels.get(o.key) || displayTagLabel(o.key) }));
    // Тег текущей игры ищут чаще всего, поэтому он первый.
    return [...rows.filter((o) => gameTags.includes(o.key)), ...rows.filter((o) => !gameTags.includes(o.key))];
  }, [options, pool, gameTags]);

  if (!normalized.length) return null;

  const pad = size === 'xs' ? 'px-1.5 py-0.5 text-[10px]' : 'px-2 py-1 text-xs';

  return (
    <div className="flex flex-wrap gap-1.5">
      {normalized.map((tag) => {
        const active = value.includes(tag.key);
        return (
          <button
            key={tag.key}
            type="button"
            onClick={() => onChange(toggleTag(value, tag.key))}
            className={[
              'rounded-full border transition-colors',
              pad,
              active
                ? 'border-indigo-400/60 bg-indigo-500/20 text-indigo-100'
                : gameTags.includes(tag.key)
                  ? 'border-amber-300/50 bg-amber-400/10 text-amber-100 hover:bg-amber-400/20'
                  : 'border-white/15 bg-white/5 text-white/60 hover:bg-white/10 hover:text-white/80',
            ].join(' ')}
            title={gameTags.includes(tag.key) ? 'Тег текущей игры' : tag.key}
          >
            {tag.label}
          </button>
        );
      })}
      {value.length > 0 ? (
        <button
          type="button"
          onClick={() => onChange([])}
          className={`rounded-full border border-white/10 text-white/40 hover:text-white/70 ${pad}`}
        >
          Сброс
        </button>
      ) : null}
      {onByTagChange ? (
        <button
          type="button"
          aria-pressed={Boolean(byTag)}
          onClick={() => onByTagChange(!byTag)}
          title="Собрать список по тегам"
          className={`rounded-full border ${pad} ${
            byTag ? 'border-indigo-400/60 text-indigo-100' : 'border-white/10 text-white/40 hover:text-white/70'
          }`}
        >
          ⇅ По тегу
        </button>
      ) : null}
    </div>
  );
}
