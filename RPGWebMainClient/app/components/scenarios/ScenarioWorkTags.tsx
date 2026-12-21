'use client';

import { useMemo, useState } from 'react';
import { Check, Plus, Tags, X } from 'lucide-react';
import { Popover, PopoverContent, PopoverTrigger } from '@/components/ui/popover';
import { Input } from '@/components/ui/input';
import { useScenarioTagsStore } from '@/app/services/stores/scenarioTags';
import { useWorkTags, useWorkTagsStore } from '@/app/services/stores/workTags';
import { ScenarioScopedApiService } from '@/app/services/api/scenario_scoped';

/**
 * «Над чем работаю»: теги, по которым отфильтрованы все вкладки сценария.
 * Всё новое в сценарии получает их само. Теги фронтов тоже здесь.
 */
export function ScenarioWorkTags({ scenarioId }: { scenarioId: string }) {
  const pool = useScenarioTagsStore((s) => s.pool);
  const reload = useScenarioTagsStore((s) => s.load);
  const selected = useWorkTags(scenarioId);
  const setTags = useWorkTagsStore((s) => s.setTags);
  const [open, setOpen] = useState(false);
  const [query, setQuery] = useState('');

  const label = (key: string) => pool.find((t) => t.key === key)?.label ?? key;
  const color = (key: string) => pool.find((t) => t.key === key)?.color ?? null;

  const options = useMemo(() => {
    const q = query.trim().toLowerCase();
    return [...pool]
      .filter((t) => !q || t.label.toLowerCase().includes(q) || t.key.toLowerCase().includes(q))
      .sort((a, b) => (a.kind === b.kind ? a.label.localeCompare(b.label, 'ru') : a.kind === 'front' ? 1 : -1));
  }, [pool, query]);

  const name = query.trim();
  const exists = pool.some((t) => t.label.toLowerCase() === name.toLowerCase() || t.key === name);
  const [creating, setCreating] = useState(false);
  const createTag = async () => {
    if (!name || exists) return;
    setCreating(true);
    try {
      const tag = await new ScenarioScopedApiService(scenarioId).createScenarioTag({ key: name, label: name });
      await reload(scenarioId);
      setTags(scenarioId, [...selected, tag.key]);
      setQuery('');
    } finally {
      setCreating(false);
    }
  };

  const toggle = (key: string) =>
    setTags(scenarioId, selected.includes(key) ? selected.filter((k) => k !== key) : [...selected, key]);

  return (
    <div className="flex min-w-0 flex-1 flex-wrap items-center gap-1.5">
      <Popover
        open={open}
        onOpenChange={(v) => {
          setOpen(v);
          if (v) void reload(scenarioId);
        }}
      >
        <PopoverTrigger asChild>
          <button
            type="button"
            className={`flex h-9 items-center gap-1.5 rounded-md border px-3 text-sm ${
              selected.length
                ? 'border-amber-500/70 bg-amber-900/30 text-amber-100'
                : 'border-gray-700 text-gray-300 hover:border-gray-500'
            }`}
            title="Показывать только объекты с этими тегами. Новые объекты получат их сами."
          >
            <Tags className="h-4 w-4" />
            {selected.length ? 'Работаю над' : 'Теги'}
          </button>
        </PopoverTrigger>
        <PopoverContent align="start" className="w-72 border-gray-700 bg-gray-900 p-2 text-white">
          <Input
            autoFocus
            placeholder="Найти тег"
            value={query}
            onChange={(e) => setQuery(e.target.value)}
            onKeyDown={(e) => {
              if (e.key === 'Enter' && name && !exists && !options.length) void createTag();
            }}
            className="mb-2 h-8 border-gray-700 bg-gray-800"
          />
          {name && !exists ? (
            <button
              type="button"
              disabled={creating}
              onClick={() => void createTag()}
              className="mb-1 flex w-full items-center gap-2 rounded px-2 py-1 text-left text-sm text-amber-200 hover:bg-gray-800"
            >
              <Plus className="h-3.5 w-3.5" /> Создать тег «{name}» и работать с ним
            </button>
          ) : null}
          <div className="max-h-72 space-y-0.5 overflow-y-auto">
            {options.map((t) => {
              const on = selected.includes(t.key);
              return (
                <button
                  key={t.key}
                  type="button"
                  onClick={() => toggle(t.key)}
                  className={`flex w-full items-center gap-2 rounded px-2 py-1 text-left text-sm ${on ? 'bg-amber-900/40' : 'hover:bg-gray-800'}`}
                >
                  <span className="flex h-4 w-4 items-center justify-center">{on && <Check className="h-3.5 w-3.5" />}</span>
                  {t.color && <span className="h-2.5 w-2.5 shrink-0 rounded-full" style={{ background: t.color }} />}
                  <span className="min-w-0 flex-1 truncate">{t.label}</span>
                  {t.kind === 'front' && <span className="text-[10px] text-gray-500">фронт</span>}
                </button>
              );
            })}
            {!options.length && !name && <div className="px-2 py-1 text-sm text-gray-500">Тегов пока нет — введите название.</div>}
          </div>
          <p className="mt-2 border-t border-gray-800 pt-2 text-[11px] leading-snug text-gray-500">
            Вкладки показывают только объекты со всеми выбранными тегами. Всё, что создаёте, получает эти теги.
          </p>
        </PopoverContent>
      </Popover>
      {selected.map((key) => (
        <span
          key={key}
          className="flex items-center gap-1 rounded-full border border-amber-600/50 bg-amber-900/30 py-0.5 pl-2 pr-1 text-xs text-amber-100"
        >
          {color(key) && <span className="h-2 w-2 rounded-full" style={{ background: color(key)! }} />}
          {label(key)}
          <button type="button" title="Убрать" onClick={() => toggle(key)} className="rounded-full p-0.5 hover:bg-amber-800/60">
            <X className="h-3 w-3" />
          </button>
        </span>
      ))}
    </div>
  );
}
