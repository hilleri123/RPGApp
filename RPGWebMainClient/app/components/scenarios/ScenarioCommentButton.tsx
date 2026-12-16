'use client';

import { useEffect, useMemo, useRef, useState } from 'react';
import { MessageSquarePlus, X } from 'lucide-react';
import { Button } from '@/components/ui/button';
import { Dialog, DialogContent, DialogHeader, DialogTitle } from '@/components/ui/dialog';
import { Input } from '@/components/ui/input';
import { Textarea } from '@/components/ui/textarea';
import { captureViewport } from '@/app/lib/captureViewport';
import { ScenarioScopedApiService, type ScenarioSearchHit } from '@/app/services/api/scenario_scoped';
import type { TodoElementType, TodoPriority } from '@/app/services/types2';
import { useScenario } from './ScenarioContext';

const ROOT_ID = 'scenario-comment-root';

const ELEMENT_OF: Partial<Record<ScenarioSearchHit['type'], TodoElementType>> = {
  story_beat: 'story_beat', location: 'location', player_character: 'character', npc: 'npc',
  game_item: 'item', note: 'note', counter: 'counter',
};

/**
 * Клик мимо открытой карточки её закрывает, и несохранённые правки пропадают.
 * Карточка слушает document, там же и React, поэтому останавливать надо раньше — на самом узле.
 */
function keepDialogsOpen(node: HTMLDivElement | null) {
  node?.addEventListener('pointerdown', (e) => e.stopPropagation());
}

/** Кнопка «Комментарий» на любой странице заготовки: снимок экрана, текст и объект, если он есть. */
export function ScenarioCommentButton() {
  const { scenario, scenarioId, canEditEntities, createTodo, attachTodoScreenshot } = useScenario();
  const api = useMemo(() => new ScenarioScopedApiService(scenarioId), [scenarioId]);
  const textRef = useRef<HTMLTextAreaElement>(null);
  const [busy, setBusy] = useState(false);
  const [open, setOpen] = useState(false);
  const [shot, setShot] = useState<string | null>(null);
  const [text, setText] = useState('');
  const [priority, setPriority] = useState<TodoPriority>('medium');
  const [query, setQuery] = useState('');
  const [hits, setHits] = useState<ScenarioSearchHit[]>([]);
  const [about, setAbout] = useState<ScenarioSearchHit | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [notice, setNotice] = useState<string | null>(null);

  useEffect(() => {
    if (!notice) return;
    const t = setTimeout(() => setNotice(null), 4000);
    return () => clearTimeout(t);
  }, [notice]);

  useEffect(() => {
    if (!open || !query.trim()) {
      setHits([]);
      return;
    }
    let gone = false;
    const t = setTimeout(() => {
      api.searchEntities({ q: query, types: [], tags: [], limit: 8 })
        .then((rows) => !gone && setHits(rows.filter((row) => ELEMENT_OF[row.type])))
        .catch(() => !gone && setHits([]));
    }, 250);
    return () => { gone = true; clearTimeout(t); };
  }, [open, query, api]);

  if (!scenario || scenario.is_session_snapshot || !canEditEntities) return null;

  const start = async () => {
    if (busy) return;
    setBusy(true);
    setError(null);
    setShot(await captureViewport([ROOT_ID, 'dev-feedback-root']));
    setOpen(true);
    setBusy(false);
  };

  const send = async () => {
    setBusy(true);
    setError(null);
    try {
      const made = await createTodo({
        element_type: about ? ELEMENT_OF[about.type]! : 'scenario',
        element_id: about?.id ?? null,
        element_name: about?.name ?? null,
        text: text.trim(),
        priority,
      });
      let lost = false;
      if (shot) {
        try {
          await attachTodoScreenshot(made.id, shot);
        } catch {
          lost = true;
        }
      }
      setOpen(false);
      setText('');
      setQuery('');
      setAbout(null);
      setPriority('medium');
      setNotice(lost ? 'Сохранено, но без снимка экрана' : 'Комментарий сохранён');
    } catch (e: any) {
      setError(e?.message ?? 'Комментарий не сохранился');
    } finally {
      setBusy(false);
    }
  };

  return (
    <>
      <div
        id={ROOT_ID}
        ref={keepDialogsOpen}
        style={{ position: 'fixed', left: 16, bottom: 16, zIndex: 2147482000, pointerEvents: 'auto' }}
      >
        {notice && <div className="mb-2 rounded bg-emerald-900/90 px-3 py-1.5 text-xs text-emerald-100">{notice}</div>}
        {!open && (
          <button
            type="button"
            onClick={() => void start()}
            disabled={busy}
            title="Оставить комментарий к сценарию"
            className="flex items-center gap-1.5 rounded-full bg-amber-600 px-3 py-2 text-sm font-medium text-white shadow-lg hover:bg-amber-500 disabled:opacity-60"
          >
            <MessageSquarePlus className="h-4 w-4" />
            {busy ? 'Снимаю…' : 'Комментарий'}
          </button>
        )}
      </div>

      <Dialog open={open} onOpenChange={(next) => !busy && setOpen(next)}>
        <DialogContent
          onOpenAutoFocus={(e) => {
            // Поверх открытой карточки фокус иначе встаёт на крестик, и пробел закрывает окно.
            e.preventDefault();
            textRef.current?.focus();
          }}
        >
          <DialogHeader>
            <DialogTitle>Комментарий к сценарию</DialogTitle>
          </DialogHeader>
          <div className="mx-auto max-w-xl space-y-3">
            <Textarea
              ref={textRef}
              rows={5}
              value={text}
              onChange={(e) => setText(e.target.value)}
              placeholder="Что добавить, поправить или придумать"
            />
            {about ? (
              <div className="flex items-center gap-2 text-sm">
                <span className="text-gray-400">К объекту:</span> {about.name}
                <button type="button" onClick={() => setAbout(null)} title="Убрать" className="text-gray-500 hover:text-gray-200">
                  <X className="h-4 w-4" />
                </button>
              </div>
            ) : (
              <div>
                <Input value={query} onChange={(e) => setQuery(e.target.value)} placeholder="К какому объекту (необязательно)" />
                {hits.length > 0 && (
                  <ul className="mt-1 max-h-40 overflow-y-auto rounded border border-gray-700">
                    {hits.map((hit) => (
                      <li key={`${hit.type}:${hit.id}`}>
                        <button
                          type="button"
                          onClick={() => { setAbout(hit); setQuery(''); }}
                          className="w-full px-2 py-1 text-left text-sm hover:bg-white/5"
                        >
                          {hit.name}
                        </button>
                      </li>
                    ))}
                  </ul>
                )}
              </div>
            )}
            <label className="flex items-center gap-2 text-sm text-gray-400">
              Важность
              <select
                value={priority}
                onChange={(e) => setPriority(e.target.value as TodoPriority)}
                className="rounded border border-gray-700 bg-gray-900 px-2 py-1 text-gray-200"
              >
                <option value="high">Высокая</option>
                <option value="medium">Средняя</option>
                <option value="low">Низкая</option>
              </select>
            </label>
            {shot ? (
              <div className="relative">
                <img src={shot} alt="Снимок экрана" className="max-h-48 w-full rounded border border-gray-800 object-contain" />
                <button
                  type="button"
                  onClick={() => setShot(null)}
                  title="Не прикладывать снимок"
                  className="absolute right-1 top-1 rounded bg-black/70 p-1 text-gray-200 hover:text-white"
                >
                  <X className="h-4 w-4" />
                </button>
              </div>
            ) : null}
            {error && <div className="text-sm text-red-400">{error}</div>}
            <div className="flex justify-end gap-2">
              <Button variant="ghost" size="sm" onClick={() => setOpen(false)} disabled={busy}>Отмена</Button>
              <Button size="sm" onClick={() => void send()} disabled={busy || !text.trim()}>
                {busy ? 'Сохраняю…' : 'Сохранить'}
              </Button>
            </div>
          </div>
        </DialogContent>
      </Dialog>
    </>
  );
}
