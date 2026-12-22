'use client';

import { useMemo, useState } from 'react';
import { ChevronDown, ChevronRight, LogIn, Map as MapIcon } from 'lucide-react';
import { HoverCard, HoverCardContent, HoverCardTrigger } from '@/components/ui/hover-card';
import type { Location } from '@/app/services/types2';
import type { Scene } from '@/app/services/types/session';
import MapViewerPure from '@/app/components/session/common/MapViewerPure';
import { LocationMapThumb } from '@/app/components/scenarios/cards/LocationMapThumb';
import { locationHasMap } from './CanvasDialogs';
import type { TokenLook } from './SceneCanvasView';
import { cn } from '@/lib/utils';
import { plainText } from '@/lib/plainText';

export type Who = { id: string; kind: 'character' | 'npc' | 'item' | 'obstacle' };

/** Кто где стоит: персонажи и NPC по локациям всех сцен. */
export function whoIsWhere(scenes: Scene[]): Map<string, Who[]> {
  const out = new Map<string, Who[]>();
  const put = (locationId: string | null | undefined, who: Who) => {
    if (!locationId) return;
    const key = String(locationId);
    const list = out.get(key) ?? [];
    if (!list.some((item) => item.id === who.id)) list.push(who);
    out.set(key, list);
  };
  for (const scene of scenes) {
    const buckets = scene.containers ?? [];
    if (buckets.length) {
      for (const bucket of buckets) {
        for (const id of bucket.character_ids ?? []) put(bucket.location_id, { id: String(id), kind: 'character' });
        for (const id of [...(bucket.public?.npc_ids ?? []), ...(bucket.private?.npc_ids ?? [])]) {
          put(bucket.location_id, { id: String(id), kind: 'npc' });
        }
        for (const id of [...(bucket.public?.item_ids ?? []), ...(bucket.private?.item_ids ?? [])]) {
          put(bucket.location_id, { id: String(id), kind: 'item' });
        }
      }
    } else {
      const at = scene.location?.id;
      for (const character of scene.characters ?? []) put(at, { id: String(character.id), kind: 'character' });
      for (const npc of [...((scene.public as any)?.npcs ?? []), ...((scene.private as any)?.npcs ?? [])]) {
        put(at, { id: String(npc.id), kind: 'npc' });
      }
      for (const item of [...((scene.public as any)?.items ?? []), ...((scene.private as any)?.items ?? [])]) {
        put(at, { id: String(item.id), kind: 'item' });
      }
    }
  }
  return out;
}

export function MapPeek({ loc }: { loc: Location }) {
  if (!locationHasMap(loc)) return <span className="inline-block h-6 w-6 shrink-0" />;
  return (
    <HoverCard openDelay={150} closeDelay={50}>
      <HoverCardTrigger asChild>
        <span className="inline-block h-6 w-6 shrink-0 overflow-hidden rounded">
          <span className="block origin-top-left scale-50">
            <LocationMapThumb location={loc as any} />
          </span>
        </span>
      </HoverCardTrigger>
      <HoverCardContent side="right" className="w-80 border-gray-700 bg-gray-900 p-1">
        <div className="mb-1 truncate px-1 text-xs text-gray-300">{loc.name}</div>
        <div className="h-52 overflow-hidden rounded">
          <MapViewerPure location={loc} interactive={false} dimHidden className="h-full w-full" />
        </div>
      </HoverCardContent>
    </HoverCard>
  );
}

const KIND_TITLE: Record<Who['kind'], string> = { character: 'Персонажи', npc: 'NPC', item: 'Предметы', obstacle: 'Препятствия' };

function WhoSquares({ who, looks }: { who: Who[]; looks: Record<string, TokenLook> }) {
  return (
    <div className="space-y-2">
      {(['character', 'npc', 'item', 'obstacle'] as const).map((kind) => {
        const list = who.filter((item) => item.kind === kind);
        if (!list.length) return null;
        return (
          <div key={kind}>
            <div className="mb-1 text-[11px] uppercase tracking-wide text-gray-500">{KIND_TITLE[kind]}</div>
            <div className="flex flex-wrap gap-2">
              {list.map((item) => {
                const look = looks[item.id];
                return (
                  <div key={item.id} className="flex w-14 flex-col items-center gap-0.5">
                    <div
                      className={cn(
                        'flex h-10 w-10 items-center justify-center overflow-hidden rounded-md p-1.5 [&_img]:h-full [&_img]:w-full [&_svg]:h-full [&_svg]:w-full',
                        look?.dark ? 'text-gray-800' : 'text-white',
                      )}
                      style={{ backgroundColor: look?.color ?? '#475569' }}
                    >
                      {look?.icon}
                    </div>
                    <div className="w-full truncate text-center text-[10px] text-gray-300">{look?.name ?? '—'}</div>
                  </div>
                );
              })}
            </div>
          </div>
        );
      })}
    </div>
  );
}

/** Большая подсказка по локации: карта, начало описания, кто и что там есть. */
export function LocationCard({
  loc,
  who,
  looks,
  map,
  empty = 'Здесь никого и ничего.',
  children,
}: {
  loc: Location;
  who: Who[];
  looks: Record<string, TokenLook>;
  /** Своя картинка вместо карты локации — например, холст с фишками и рисунками. */
  map?: React.ReactNode;
  empty?: string;
  children?: React.ReactNode;
}) {
  const forMaster = plainText(loc.description_for_master);
  const forPlayers = plainText(loc.description_for_players);
  return (
    <div className="space-y-3">
      <div className="text-base font-semibold text-white">{loc.name}</div>
      {map ?? (locationHasMap(loc) ? (
        <div className="h-40 overflow-hidden rounded border border-gray-700">
          <MapViewerPure location={loc} interactive={false} dimHidden className="h-full w-full" />
        </div>
      ) : null)}
      {forMaster ? (
        <div>
          <div className="mb-0.5 text-[11px] uppercase tracking-wide text-gray-500">Мастеру</div>
          <p className="line-clamp-6 text-sm text-gray-200">{forMaster}</p>
        </div>
      ) : null}
      {forPlayers && forPlayers !== forMaster ? (
        <div>
          <div className="mb-0.5 text-[11px] uppercase tracking-wide text-gray-500">Игрокам</div>
          <p className="line-clamp-4 text-sm text-gray-300">{forPlayers}</p>
        </div>
      ) : null}
      {who.length ? <WhoSquares who={who} looks={looks} /> : <div className="text-xs text-gray-500">{empty}</div>}
      {children}
    </div>
  );
}

/**
 * Дерево локаций: сворачивается, у каждой маленькая карта и большая карточка при наведении,
 * точками видно, где персонажи и NPC. Что делать с локацией — решает тот, кто показывает дерево.
 */
export function LocationTreeView({
  locations,
  rootId,
  currentId,
  scenes,
  looks,
  showWho,
  action,
  note,
  dimmed,
}: {
  locations: Location[];
  rootId: string | null;
  /** Локация, где сейчас сцена: подсвечена. */
  currentId: string;
  scenes: Scene[];
  looks: Record<string, TokenLook>;
  showWho: boolean;
  /** Кнопка на строке, видна при наведении. */
  action?: (loc: Location) => React.ReactNode;
  /** Пометка справа от имени. */
  note?: (loc: Location) => React.ReactNode;
  dimmed?: (loc: Location) => boolean;
}) {
  const [closed, setClosed] = useState<Set<string>>(() => new Set());

  const children = useMemo(() => {
    const ids = new Set(locations.map((loc) => String(loc.id)));
    const map = new Map<string, Location[]>();
    for (const loc of locations) {
      const parent = loc.parent_location_id && ids.has(String(loc.parent_location_id)) ? String(loc.parent_location_id) : '';
      map.set(parent, [...(map.get(parent) ?? []), loc]);
    }
    return map;
  }, [locations]);
  const roots = useMemo(
    () => (rootId ? locations.filter((loc) => String(loc.id) === rootId) : (children.get('') ?? [])),
    [children, locations, rootId],
  );
  const where = useMemo(() => whoIsWhere(scenes), [scenes]);

  const toggle = (id: string) => setClosed((set) => {
    const next = new Set(set);
    if (next.has(id)) next.delete(id);
    else next.add(id);
    return next;
  });

  const row = (loc: Location, depth: number): React.ReactNode => {
    const id = String(loc.id);
    const kids = children.get(id) ?? [];
    const open = !closed.has(id);
    const all = where.get(id) ?? [];
    const who = showWho ? all.filter((item) => item.kind !== 'item') : [];
    return (
      <div key={id}>
        <div
          style={{ paddingLeft: `${depth * 1.1}rem` }}
          className={cn(
            'group flex items-center gap-1.5 rounded py-0.5 pr-1 text-sm hover:bg-gray-800/70',
            id === currentId && 'bg-emerald-900/40 ring-1 ring-emerald-600',
            dimmed?.(loc) && 'opacity-50',
          )}
        >
          <button
            type="button"
            className={cn('flex h-5 w-5 shrink-0 items-center justify-center text-gray-400 hover:text-white', !kids.length && 'invisible')}
            onClick={() => toggle(id)}
            title={open ? 'Свернуть' : 'Развернуть'}
          >
            {open ? <ChevronDown className="h-4 w-4" /> : <ChevronRight className="h-4 w-4" />}
          </button>
          <MapPeek loc={loc} />
          <HoverCard openDelay={350} closeDelay={80}>
            <HoverCardTrigger asChild>
              <span className="min-w-0 flex-1 cursor-default truncate">
                {loc.name}
                {id === currentId ? <span className="ml-2 text-[10px] text-emerald-300">сцена здесь</span> : null}
                {note ? note(loc) : null}
              </span>
            </HoverCardTrigger>
            <HoverCardContent side="right" align="start" className="max-h-[80vh] w-[28rem] overflow-auto border-gray-700 bg-gray-900 p-3">
              <LocationCard loc={loc} who={all} looks={looks} />
            </HoverCardContent>
          </HoverCard>
          {who.length ? (
            <span className="flex shrink-0 items-center gap-0.5">
              {who.slice(0, 8).map((item) => {
                const look = looks[item.id];
                return (
                  <span
                    key={item.id}
                    title={`${item.kind === 'character' ? 'Персонаж' : 'NPC'}: ${look?.name ?? ''}`}
                    className={cn('inline-block h-3 w-3 border border-black/40', item.kind === 'character' ? 'rounded-full' : 'rounded-sm')}
                    style={{ backgroundColor: look?.color ?? '#64748b' }}
                  />
                );
              })}
              {who.length > 8 ? <span className="text-[10px] text-gray-400">+{who.length - 8}</span> : null}
            </span>
          ) : null}
          {action ? <span className="shrink-0 opacity-0 group-hover:opacity-100 focus-within:opacity-100">{action(loc)}</span> : null}
        </div>
        {open ? kids.map((kid) => row(kid, depth + 1)) : null}
      </div>
    );
  };

  return <div>{roots.map((loc) => row(loc, 0))}</div>;
}

/** Вкладка «Локация»: то же дерево, кнопка «Сюда» переносит сцену. */
export function LocationTreeTab({
  locations,
  rootId,
  scene,
  scenes,
  looks,
  onApply,
}: {
  locations: Location[];
  rootId: string | null;
  scene: Scene;
  scenes: Scene[];
  looks: Record<string, TokenLook>;
  onApply: (locationId: string) => void;
}) {
  const currentId = String(scene.location?.id ?? '');
  const [showWho, setShowWho] = useState(true);
  return (
    <div className="flex h-full min-h-0 flex-col gap-2 p-3 text-gray-200">
      <TreeHeader showWho={showWho} setShowWho={setShowWho}>
        <span className="text-gray-400">Сцена сейчас: {scene.location?.name ?? '—'}</span>
      </TreeHeader>
      <div className="min-h-0 max-w-xl flex-1 overflow-auto">
        <LocationTreeView
          locations={locations}
          rootId={rootId}
          currentId={currentId}
          scenes={scenes}
          looks={looks}
          showWho={showWho}
          action={(loc) => (String(loc.id) === currentId ? null : (
            <RowButton title={`Перенести сцену в «${loc.name}»`} onClick={() => onApply(String(loc.id))}>
              <LogIn className="h-3 w-3" /> Сюда
            </RowButton>
          ))}
        />
      </div>
    </div>
  );
}

export function TreeHeader({
  showWho,
  setShowWho,
  children,
}: {
  showWho: boolean;
  setShowWho: (on: boolean) => void;
  children?: React.ReactNode;
}) {
  return (
    <div className="flex flex-wrap items-center gap-3 text-xs">
      {children}
      <label className="flex items-center gap-1.5">
        <input type="checkbox" checked={showWho} onChange={(event) => setShowWho(event.target.checked)} />
        Где персонажи и NPC
      </label>
      <span className="flex items-center gap-1 text-gray-500">
        <MapIcon className="h-3 w-3" /> наведи на карту или имя — подробнее
      </span>
    </div>
  );
}

export function RowButton({ title, onClick, children }: { title: string; onClick: () => void; children: React.ReactNode }) {
  return (
    <button
      type="button"
      title={title}
      onClick={onClick}
      className="flex items-center gap-1 rounded border border-gray-700 px-1.5 py-0.5 text-[11px] text-gray-300 hover:border-sky-500 hover:text-white"
    >
      {children}
    </button>
  );
}
