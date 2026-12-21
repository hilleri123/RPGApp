'use client';

import { useEffect, useMemo, useState } from 'react';
import { Check, Loader2, Search } from 'lucide-react';
import { Dialog, DialogContent, DialogHeader, DialogTitle } from '@/components/ui/dialog';
import { Input } from '@/components/ui/input';
import { Button } from '@/components/ui/button';
import { useScenarioTagsStore } from '@/app/services/stores/scenarioTags';

export type SearchEntry = { type: string; id: string; name: string; tags: string[] };

/**
 * Расширенный поиск объектов сценария: подстрока, типы, теги (все выбранные сразу).
 * Можно отметить несколько объектов или взять всё найденное — например, всё с тегом.
 */
export function AdvancedEntitySearchDialog({
  open,
  onClose,
  title = 'Расширенный поиск',
  entries,
  typeLabels,
  initialTypes,
  exclude,
  addLabel = 'Добавить',
  single = false,
  onAdd,
}: {
  open: boolean;
  onClose: () => void;
  title?: string;
  entries: SearchEntry[];
  typeLabels: Record<string, string>;
  initialTypes?: string[];
  /** Уже добавленные: `${type}:${id}`. */
  exclude?: Set<string>;
  addLabel?: string;
  /** Выбор одного: клик по строке сразу выбирает и закрывает. */
  single?: boolean;
  onAdd: (picked: SearchEntry[]) => Promise<void> | void;
}) {
  const pool = useScenarioTagsStore((s) => s.pool);
  const [query, setQuery] = useState('');
  const [types, setTypes] = useState<string[]>(initialTypes ?? Object.keys(typeLabels));
  const [tags, setTags] = useState<string[]>([]);
  const [picked, setPicked] = useState<Set<string>>(new Set());
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);

  useEffect(() => {
    if (!open) return;
    setQuery('');
    setTypes(initialTypes ?? Object.keys(typeLabels));
    setTags([]);
    setPicked(new Set());
    setError(null);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [open]);

  const keyOf = (e: SearchEntry) => `${e.type}:${e.id}`;
  const label = (key: string) => pool.find((t) => t.key === key)?.label ?? key;

  const candidates = useMemo(
    () => entries.filter((e) => !exclude?.has(keyOf(e))),
    [entries, exclude],
  );

  // Теги, которые вообще есть у объектов: из них и выбираем.
  const tagOptions = useMemo(() => {
    const seen = new Set<string>();
    for (const e of candidates) for (const t of e.tags) seen.add(t);
    return Array.from(seen).sort((a, b) => label(a).localeCompare(label(b), 'ru'));
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [candidates, pool]);

  const found = useMemo(() => {
    const q = query.trim().toLowerCase();
    return candidates.filter(
      (e) =>
        types.includes(e.type) &&
        tags.every((t) => e.tags.includes(t)) &&
        (!q || e.name.toLowerCase().includes(q)),
    );
  }, [candidates, types, tags, query]);

  const toggle = <T,>(list: T[], v: T) => (list.includes(v) ? list.filter((x) => x !== v) : [...list, v]);
  const togglePick = (e: SearchEntry) =>
    setPicked((p) => {
      const next = new Set(p);
      if (next.has(keyOf(e))) next.delete(keyOf(e));
      else next.add(keyOf(e));
      return next;
    });

  const chosen = candidates.filter((e) => picked.has(keyOf(e)));
  const multiType = Object.keys(typeLabels).length > 1;

  const add = async (list: SearchEntry[] = chosen) => {
    setBusy(true);
    setError(null);
    try {
      await onAdd(list);
      onClose();
    } catch (e: any) {
      setError(e?.message ?? 'Не получилось');
    } finally {
      setBusy(false);
    }
  };

  const chip = (on: boolean) =>
    `rounded-full border px-2 py-0.5 text-xs ${on ? 'border-violet-400 bg-violet-900/50 text-violet-100' : 'border-zinc-700 text-gray-400 hover:border-zinc-500'}`;

  return (
    <Dialog open={open} onOpenChange={(v) => !v && onClose()}>
      <DialogContent className="max-w-3xl border-zinc-700 bg-zinc-950 text-white">
        <DialogHeader>
          <DialogTitle>{title}</DialogTitle>
        </DialogHeader>
        <div className="space-y-3">
          <div className="relative">
            <Search className="absolute left-2.5 top-1/2 h-4 w-4 -translate-y-1/2 text-gray-500" />
            <Input
              autoFocus
              placeholder="Часть названия"
              value={query}
              onChange={(e) => setQuery(e.target.value)}
              className="border-zinc-700 bg-zinc-900 pl-8"
            />
          </div>
          {multiType && (
            <div className="flex flex-wrap items-center gap-1.5">
              <span className="mr-1 text-xs text-gray-500">Типы:</span>
              {Object.entries(typeLabels).map(([t, l]) => (
                <button key={t} type="button" className={chip(types.includes(t))} onClick={() => setTypes((x) => toggle(x, t))}>
                  {l}
                </button>
              ))}
            </div>
          )}
          {tagOptions.length > 0 && (
            <div className="flex flex-wrap items-center gap-1.5">
              <span className="mr-1 text-xs text-gray-500">Теги:</span>
              {tagOptions.map((t) => (
                <button key={t} type="button" className={chip(tags.includes(t))} onClick={() => setTags((x) => toggle(x, t))}>
                  {label(t)}
                </button>
              ))}
            </div>
          )}

          <div className="flex items-center justify-between text-xs text-gray-400">
            <span>Найдено: {found.length}</span>
            {!single && (
            <div className="flex gap-3">
              <button
                type="button"
                className="hover:text-white disabled:opacity-40"
                disabled={!found.length}
                onClick={() => setPicked((p) => new Set([...p, ...found.map(keyOf)]))}
              >
                Выбрать все найденные
              </button>
              <button type="button" className="hover:text-white disabled:opacity-40" disabled={!picked.size} onClick={() => setPicked(new Set())}>
                Снять выбор
              </button>
            </div>
            )}
          </div>

          <ul className="max-h-[45vh] space-y-0.5 overflow-y-auto pr-1">
            {found.map((e) => {
              const on = picked.has(keyOf(e));
              return (
                <li key={keyOf(e)}>
                  <button
                    type="button"
                    disabled={busy}
                    onClick={() => (single ? void add([e]) : togglePick(e))}
                    className={`flex w-full items-center gap-2 rounded px-2 py-1 text-left text-sm ${on ? 'bg-violet-900/40' : 'hover:bg-zinc-900'}`}
                  >
                    {!single && (
                      <span className={`flex h-4 w-4 shrink-0 items-center justify-center rounded border ${on ? 'border-violet-400 bg-violet-600' : 'border-zinc-600'}`}>
                        {on && <Check className="h-3 w-3" />}
                      </span>
                    )}
                    <span className="min-w-0 flex-1 truncate">{e.name}</span>
                    {multiType && <span className="text-[11px] text-gray-500">{typeLabels[e.type] ?? e.type}</span>}
                  </button>
                </li>
              );
            })}
            {!found.length && <li className="px-2 py-1 text-sm text-gray-500">Ничего не нашлось.</li>}
          </ul>

          {error && <div className="text-sm text-red-400">{error}</div>}
          <div className="flex justify-end gap-2 border-t border-zinc-800 pt-3">
            <Button type="button" variant="ghost" onClick={onClose}>Отмена</Button>
            {!single && (
              <Button type="button" disabled={!chosen.length || busy} onClick={() => void add()}>
                {busy && <Loader2 className="mr-1 h-4 w-4 animate-spin" />}
                {addLabel} ({chosen.length})
              </Button>
            )}
          </div>
        </div>
      </DialogContent>
    </Dialog>
  );
}
