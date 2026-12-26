'use client';

import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { Search, Loader2 } from 'lucide-react';
import { Button } from '@/components/ui/button';
import { Input } from '@/components/ui/input';
import { Dialog, DialogContent, DialogHeader, DialogTitle } from '@/components/ui/dialog';
import { ScenarioScopedApiService, type ScenarioSearchHit } from '@/app/services/api/scenario_scoped';
import { focusScenarioEntity } from '@/app/services/stores/scenarioFocus';
import { useScenarioTagsStore } from '@/app/services/stores/scenarioTags';
import { EntityTagFilterChips } from '@/app/components/scenarios/dialogs/common/EntityTagFilterChips';
import { kindOfTags } from '@/app/lib/locationKinds';
import { TYPE_COLORS, TYPE_ICONS, getNpcStyle } from '@/lib/constants';
import { Flag, type LucideIcon } from 'lucide-react';

export type SearchTargetTab =
  | 'story'
  | 'locations'
  | 'characters'
  | 'npcs'
  | 'items'
  | 'notes'
  | 'counters'
  | 'fronts';

const TYPE_META: Record<ScenarioSearchHit['type'], { label: string; tab: SearchTargetTab }> = {
  story_beat: { label: 'Сюжет', tab: 'story' },
  location: { label: 'Локация', tab: 'locations' },
  player_character: { label: 'Персонаж', tab: 'characters' },
  npc: { label: 'NPC', tab: 'npcs' },
  game_item: { label: 'Предмет', tab: 'items' },
  note: { label: 'Заметка', tab: 'notes' },
  counter: { label: 'Счётчик', tab: 'counters' },
  front: { label: 'Фронт', tab: 'fronts' },
};

/** Цвет и значок вида — те же, что у карточек во вкладках сценария. */
function hitLook(hit: ScenarioSearchHit): { color: string; Icon: LucideIcon } {
  switch (hit.type) {
    case 'npc': {
      const style = getNpcStyle(hit.tags.includes('dead'), hit.tags.includes('enemy'));
      return { color: style.color, Icon: style.icon };
    }
    case 'game_item':
      return { color: TYPE_COLORS.item, Icon: TYPE_ICONS.item };
    case 'location':
      return { color: TYPE_COLORS.location, Icon: TYPE_ICONS.location };
    case 'player_character':
      return { color: TYPE_COLORS.character, Icon: TYPE_ICONS.character };
    case 'note':
      return { color: TYPE_COLORS.note, Icon: TYPE_ICONS.note };
    case 'counter':
      return { color: TYPE_COLORS.counter, Icon: TYPE_ICONS.counter };
    case 'story_beat':
      return { color: TYPE_COLORS.story_beat, Icon: TYPE_ICONS.story_beat };
    case 'front':
      return { color: hit.color || '#7c3aed', Icon: Flag };
  }
}

function HitIcon({ hit }: { hit: ScenarioSearchHit }) {
  const { color, Icon } = hitLook(hit);
  const picture = hit.img_url || hit.icon_url;
  return (
    <span
      className="relative flex h-9 w-9 shrink-0 items-center justify-center overflow-hidden rounded-md border"
      style={{ borderColor: color, backgroundColor: `${color}26` }}
    >
      {picture ? (
        <img src={picture} alt="" className={hit.img_url ? 'h-full w-full object-cover' : 'h-6 w-6 object-contain'} />
      ) : (
        <Icon className="h-5 w-5" color={color === '#ffffff' ? '#e5e7eb' : color} />
      )}
    </span>
  );
}

const TYPE_FILTERS = Object.entries(TYPE_META) as [ScenarioSearchHit['type'], { label: string }][];

/** Кнопка + окно поиска по всем сущностям сценария (Ctrl/⌘+K). */
export function ScenarioSearch({
  scenarioId,
  onNavigate,
}: {
  scenarioId: string;
  onNavigate: (tab: SearchTargetTab) => void;
}) {
  const [open, setOpen] = useState(false);
  const [q, setQ] = useState('');
  const [types, setTypes] = useState<ScenarioSearchHit['type'][]>([]);
  const [tags, setTags] = useState<string[]>([]);
  const pool = useScenarioTagsStore((s) => s.pool);
  const tagOptions = useMemo(() => pool.map((t) => ({ key: t.key, label: t.label })), [pool]);
  const asked = Boolean(q.trim()) || tags.length > 0;
  const [hits, setHits] = useState<ScenarioSearchHit[]>([]);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const seq = useRef(0);

  const api = useMemo(() => new ScenarioScopedApiService(scenarioId), [scenarioId]);

  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if ((e.ctrlKey || e.metaKey) && e.key.toLowerCase() === 'k') {
        e.preventDefault();
        setOpen((v) => !v);
      }
    };
    window.addEventListener('keydown', onKey);
    return () => window.removeEventListener('keydown', onKey);
  }, []);

  useEffect(() => {
    if (!open) {
      setQ('');
      setTypes([]);
      setTags([]);
      setHits([]);
      setError(null);
    }
  }, [open]);

  useEffect(() => {
    if (!open) return;
    if (!asked) {
      setHits([]);
      return;
    }
    const id = ++seq.current;
    const t = setTimeout(async () => {
      setLoading(true);
      setError(null);
      try {
        const rows = await api.searchEntities({ q, types, tags, limit: tags.length ? 200 : 60 });
        if (id === seq.current) setHits(rows);
      } catch (e: any) {
        if (id === seq.current) {
          setError(e?.message ?? 'Поиск не удался');
          setHits([]);
        }
      } finally {
        if (id === seq.current) setLoading(false);
      }
    }, 250);
    return () => clearTimeout(t);
  }, [open, q, types, tags, asked, api]);

  const pick = useCallback(
    (hit: ScenarioSearchHit) => {
      setOpen(false);
      focusScenarioEntity(hit.id);
      onNavigate(TYPE_META[hit.type].tab);
    },
    [onNavigate],
  );

  const toggleType = (t: ScenarioSearchHit['type']) =>
    setTypes((prev) => (prev.includes(t) ? prev.filter((x) => x !== t) : [...prev, t]));

  return (
    <>
      <Button variant="outline" size="sm" onClick={() => setOpen(true)} title="Поиск по сценарию (Ctrl+K)">
        <Search className="mr-1.5 h-4 w-4" /> Поиск
        <kbd className="ml-2 hidden rounded border border-gray-600 px-1 text-[10px] text-gray-400 sm:inline">
          Ctrl K
        </kbd>
      </Button>

      <Dialog open={open} onOpenChange={setOpen}>
        <DialogContent className="max-w-xl">
          <DialogHeader>
            <DialogTitle>Поиск по сценарию</DialogTitle>
          </DialogHeader>

          <Input
            autoFocus
            placeholder="Имя, описание, текст заметки…"
            value={q}
            onChange={(e) => setQ(e.target.value)}
          />

          <div className="flex flex-wrap gap-1.5">
            {TYPE_FILTERS.map(([id, meta]) => {
              const active = types.includes(id);
              return (
                <button
                  key={id}
                  type="button"
                  onClick={() => toggleType(id)}
                  className={[
                    'rounded-full border px-2 py-0.5 text-[11px] transition-colors',
                    active
                      ? 'border-indigo-400/60 bg-indigo-500/20 text-indigo-100'
                      : 'border-white/15 bg-white/5 text-white/60 hover:bg-white/10',
                  ].join(' ')}
                >
                  {meta.label}
                </button>
              );
            })}
          </div>

          <EntityTagFilterChips options={tagOptions} value={tags} onChange={setTags} size="sm" />

          {error ? <div className="text-sm text-red-400">{error}</div> : null}

          <div className="max-h-96 space-y-1 overflow-y-auto rounded-md border border-gray-700 p-1">
            {loading && hits.length === 0 ? (
              <div className="flex items-center gap-2 p-3 text-sm text-gray-400">
                <Loader2 className="h-4 w-4 animate-spin" /> Поиск…
              </div>
            ) : !asked ? (
              <div className="p-3 text-sm text-gray-500">Начните вводить запрос или выберите тег</div>
            ) : hits.length === 0 ? (
              <div className="p-3 text-sm text-gray-400">Ничего не найдено</div>
            ) : (
              hits.map((hit) => {
                const kind = hit.type === 'location' ? kindOfTags(hit.kind ? [`loc:${hit.kind}`] : []) : null;
                const { color } = hitLook(hit);
                return (
                  <button
                    key={`${hit.type}:${hit.id}`}
                    type="button"
                    onClick={() => pick(hit)}
                    className="flex w-full items-center gap-3 rounded-md px-3 py-2 text-left hover:bg-white/5"
                    style={{ boxShadow: `inset 3px 0 0 ${color}` }}
                  >
                    <HitIcon hit={hit} />
                    <div className="min-w-0 flex-1">
                      <div className="flex items-center gap-2">
                        <span
                          className="rounded-md border px-1.5 text-[11px] text-gray-200"
                          style={{ borderColor: `${color}99`, backgroundColor: `${color}1a` }}
                        >
                          {TYPE_META[hit.type].label}
                        </span>
                        <span className="truncate font-medium">{hit.name || 'Без названия'}</span>
                        {kind ? (
                          <span className="text-[11px] text-indigo-200">
                            {kind.emoji} {kind.label}
                          </span>
                        ) : null}
                      </div>
                      {hit.snippet ? (
                        <div className="mt-0.5 truncate text-xs text-gray-400">{hit.snippet}</div>
                      ) : null}
                    </div>
                  </button>
                );
              })
            )}
          </div>
        </DialogContent>
      </Dialog>
    </>
  );
}
