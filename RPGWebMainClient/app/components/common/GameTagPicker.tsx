'use client';

import { useState } from 'react';
import { toast } from 'sonner';
import { Button } from '@/components/ui/button';
import { Input } from '@/components/ui/input';
import { ScenarioScopedApiService } from '@/app/services/api/scenario_scoped';
import { useLoadScenarioTags, useScenarioTagsStore } from '@/app/services/stores/scenarioTags';

/** Выбор тега игры: всё, что создадут за столом, получит его само. */
export function GameTagPicker({
  scenarioId,
  value,
  onChange,
}: {
  scenarioId: string;
  value: string[];
  onChange: (next: string[]) => void;
}) {
  useLoadScenarioTags(scenarioId);
  const pool = useScenarioTagsStore((s) => s.pool);
  const load = useScenarioTagsStore((s) => s.load);
  const [label, setLabel] = useState('');
  const [busy, setBusy] = useState(false);
  const tags = pool.filter((t) => t.kind !== 'front');

  const toggle = (key: string) =>
    onChange(value.includes(key) ? value.filter((k) => k !== key) : [...value, key]);

  const create = async () => {
    const name = label.trim();
    if (!name || busy) return;
    const known = tags.find((t) => t.label.toLowerCase() === name.toLowerCase());
    setBusy(true);
    try {
      const tag = known ?? (await new ScenarioScopedApiService(scenarioId).createScenarioTag({ key: name, label: name }));
      if (!known) await load(scenarioId);
      if (!value.includes(tag.key)) onChange([...value, tag.key]);
      setLabel('');
    } catch {
      toast.error('Не удалось создать тег');
    } finally {
      setBusy(false);
    }
  };

  return (
    <div className="space-y-2">
      <div className="flex flex-wrap gap-1.5">
        {tags.map((tag) => {
          const active = value.includes(tag.key);
          return (
            <button
              key={tag.id}
              type="button"
              aria-pressed={active}
              onClick={() => toggle(tag.key)}
              className={[
                'rounded-full border px-2.5 py-1 text-xs transition-colors',
                active
                  ? 'border-amber-300/70 bg-amber-400/20 text-amber-50'
                  : 'border-white/15 bg-white/5 text-white/60 hover:bg-white/10 hover:text-white/80',
              ].join(' ')}
            >
              {tag.label || tag.key}
            </button>
          );
        })}
        {!tags.length ? <span className="text-xs text-gray-500">Тегов пока нет, создайте первый</span> : null}
      </div>
      <form
        className="flex max-w-xs gap-2"
        onSubmit={(e) => {
          e.preventDefault();
          void create();
        }}
      >
        <Input
          value={label}
          onChange={(e) => setLabel(e.target.value)}
          placeholder="Новый тег"
          maxLength={60}
          className="h-8 bg-gray-900 border-gray-700 text-sm"
        />
        <Button type="submit" size="sm" variant="outline" disabled={!label.trim() || busy}>
          Создать
        </Button>
      </form>
    </div>
  );
}
