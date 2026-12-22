'use client';

import { useMemo, useState } from 'react';
import { ChevronDown, ChevronRight, Map as MapIcon } from 'lucide-react';
import { Button } from '@/components/ui/button';
import { HoverCard, HoverCardContent, HoverCardTrigger } from '@/components/ui/hover-card';
import type { Location } from '@/app/services/types2';
import type { Scene } from '@/app/services/types/session';
import MapViewerPure from '@/app/components/session/common/MapViewerPure';
import { LocationMapThumb } from '@/app/components/scenarios/cards/LocationMapThumb';
import { locationHasMap } from './CanvasDialogs';
import type { TokenLook } from './SceneCanvasView';
import { cn } from '@/lib/utils';

type Who = { id: string; kind: 'character' | 'npc' };

/** Кто где стоит: персонажи и NPC по локациям всех сцен. */
function whoIsWhere(scenes: Scene[]): Map<string, Who[]> {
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
      }
    } else {
      const at = scene.location?.id;
      for (const character of scene.characters ?? []) put(at, { id: String(character.id), kind: 'character' });
      for (const npc of [...((scene.public as any)?.npcs ?? []), ...((scene.private as any)?.npcs ?? [])]) {
        put(at, { id: String(npc.id), kind: 'npc' });
      }
    }
  }
  return out;
}

function MapPeek({ loc }: { loc: Location }) {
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

/**
 * Локации сцены деревом. Клик выбирает, «Перенести сцену сюда» применяет:
 * так можно спокойно походить по дереву и посмотреть карты.
 */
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
  const [picked, setPicked] = useState<string | null>(null);
  const [closed, setClosed] = useState<Set<string>>(() => new Set());
  const [showWho, setShowWho] = useState(true);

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
  const target = picked ?? currentId;
  const targetName = locations.find((loc) => String(loc.id) === target)?.name ?? '';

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
    const who = showWho ? (where.get(id) ?? []) : [];
    return (
      <div key={id}>
        <div
          style={{ paddingLeft: `${depth * 1.1}rem` }}
          className={cn(
            'flex items-center gap-1.5 rounded py-0.5 pr-2 text-sm',
            id === target && id !== currentId && 'bg-sky-900/50 ring-1 ring-sky-600',
            id === currentId && 'bg-emerald-900/40 ring-1 ring-emerald-600',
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
          <button type="button" className="min-w-0 flex-1 truncate text-left" onClick={() => setPicked(id)} onDoubleClick={() => onApply(id)}>
            {loc.name}
            {id === currentId ? <span className="ml-2 text-[10px] text-emerald-300">сцена здесь</span> : null}
          </button>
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
        </div>
        {open ? kids.map((kid) => row(kid, depth + 1)) : null}
      </div>
    );
  };

  return (
    <div className="flex h-full min-h-0 flex-col gap-2 p-3 text-gray-200">
      <div className="flex flex-wrap items-center gap-3 text-xs">
        <span className="text-gray-400">Сцена сейчас: {scene.location?.name ?? '—'}</span>
        <label className="flex items-center gap-1.5">
          <input type="checkbox" checked={showWho} onChange={(event) => setShowWho(event.target.checked)} />
          Где персонажи и NPC
        </label>
        <span className="flex items-center gap-1 text-gray-500">
          <MapIcon className="h-3 w-3" /> наведи на карту — увеличится
        </span>
      </div>
      <div className="min-h-0 max-w-xl flex-1 overflow-auto">{roots.map((loc) => row(loc, 0))}</div>
      <div className="flex items-center gap-2">
        <Button size="sm" disabled={!picked || picked === currentId} onClick={() => { if (picked) { onApply(picked); setPicked(null); } }}>
          Перенести сцену сюда{picked && picked !== currentId ? `: ${targetName}` : ''}
        </Button>
        {picked && picked !== currentId ? (
          <Button size="sm" variant="outline" onClick={() => setPicked(null)}>Отмена</Button>
        ) : null}
      </div>
    </div>
  );
}
