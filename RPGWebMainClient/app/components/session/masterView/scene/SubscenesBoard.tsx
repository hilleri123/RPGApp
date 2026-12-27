'use client';

import React, { useMemo } from 'react';
import type { Scene } from '@/app/services/types/session';
import { useSessionWebSocket } from '@/app/services/hooks/useSessionWebSocket';
import { NPCDraggableSquare, parseNPCFromDragEvent } from '@/app/components/common/squares/NPCDraggableSquare';
import { ItemDraggableSquare, parseGameItemFromDragEvent } from '@/app/components/common/squares/ItemDraggableSquare';
import { ObstacleDraggableSquare } from '@/app/components/common/squares/ObstacleDraggableSquare';

/** Сцена и все её подсцены вглубь: корень первым, дальше по порядку. */
export function sceneFamily(scene: Scene | null | undefined, scenes: Scene[]): Scene[] {
  if (!scene) return [];
  const byId = new Map(scenes.map((s) => [String(s.id), s]));
  let root: Scene = scene;
  const seen = new Set<string>();
  while (root.parent_scene_id && byId.has(String(root.parent_scene_id)) && !seen.has(String(root.id))) {
    seen.add(String(root.id));
    root = byId.get(String(root.parent_scene_id))!;
  }
  const out: Scene[] = [];
  const walk = (s: Scene) => {
    if (out.some((x) => x.id === s.id)) return;
    out.push(s);
    for (const child of scenes.filter((x) => String(x.parent_scene_id ?? '') === String(s.id))) walk(child);
  };
  walk(root);
  return out;
}

type Side = 'public' | 'private';

function sideIds(scene: Scene, side: Side) {
  const part: any = (scene as any)[side] ?? {};
  const ids = (list: any[] | undefined, key: string) =>
    (part[key] ?? (list ?? []).map((x: any) => x?.id) ?? []).map(String);
  return { npcs: ids(part.npcs, 'npc_ids'), items: ids(part.items, 'item_ids') };
}

/**
 * Все подсцены сразу: у каждой свой контейнер «видно игрокам / скрыто». NPC и предметы
 * перетаскиваются между ними (и из каталога слева) без переключения сцен.
 */
export function SubscenesBoard({ sessionId, scene }: { sessionId: string; scene: Scene }) {
  const { scenes, makeElementPublic, moveOutScene, setMergeSubscenes, isMaster } = useSessionWebSocket(sessionId) as any;
  const family = useMemo(() => sceneFamily(scene, (scenes ?? []) as Scene[]), [scene, scenes]);
  const root = family[0];

  if (!root || family.length < 2) {
    return <div className="p-3 text-xs text-gray-500">У этой сцены нет подсцен. Раскрой их в шапке сцены (↳).</div>;
  }

  /** Где сейчас лежит объект в этой семье сцен. */
  const whereIs = (kind: 'npcs' | 'items', id: string): { scene: Scene; side: Side } | null => {
    for (const s of family) {
      for (const side of ['public', 'private'] as const) {
        if (sideIds(s, side)[kind].includes(id)) return { scene: s, side };
      }
    }
    return null;
  };

  const drop = (target: Scene, side: Side) => (e: React.DragEvent) => {
    e.preventDefault();
    if (!isMaster) return;
    const npc = parseNPCFromDragEvent(e);
    const item = npc ? null : parseGameItemFromDragEvent(e);
    const kind = npc ? 'npcs' : item ? 'items' : null;
    const id = String(npc?.id ?? item?.id ?? '');
    if (!kind || !id) return;
    const from = whereIs(kind, id);
    if (from && from.scene.id === target.id && from.side === side) return;
    // Из другой сцены — сначала убрать оттуда, иначе объект окажется в двух сразу.
    if (from && from.scene.id !== target.id) {
      moveOutScene(from.scene.id, npc ? id : undefined, item ? id : undefined);
    }
    makeElementPublic(target.id, side === 'public', npc ? id : undefined, item ? id : undefined);
  };

  const title = (s: Scene) => s.location?.name ?? s.name ?? 'Сцена';

  const zone = (s: Scene, side: Side) => {
    const part: any = (s as any)[side] ?? {};
    const npcs: any[] = part.npcs ?? [];
    const items: any[] = part.items ?? [];
    const obstacles: any[] = part.obstacles ?? [];
    const empty = !npcs.length && !items.length && !obstacles.length;
    return (
      <div
        onDragOver={(e) => {
          e.preventDefault();
          e.dataTransfer.dropEffect = 'move';
        }}
        onDrop={drop(s, side)}
        className={`theme-zone ${side === 'public' ? 'theme-open' : 'theme-hidden'} min-h-[4.5rem] rounded border px-2 py-2 flex flex-wrap items-start gap-2 ${
          side === 'public' ? 'border-emerald-800/60 bg-emerald-950/10' : 'border-zinc-800 bg-zinc-950/30'
        }`}
      >
        <div className="w-full text-[10px] uppercase tracking-wide text-gray-500">
          {side === 'public' ? 'Видно игрокам' : 'Скрыто'}
        </div>
        {npcs.map((npc) => (
          <NPCDraggableSquare key={npc.id} npc={npc} isMaster={isMaster} draggable />
        ))}
        {items.map((item) => (
          <ItemDraggableSquare key={item.id} item={item} isMaster={isMaster} draggable />
        ))}
        {obstacles.map((obstacle) => (
          <ObstacleDraggableSquare key={obstacle.id} obstacle={obstacle} isMaster={isMaster} />
        ))}
        {empty && <div className="w-full text-center text-[11px] text-gray-600">Перетащи сюда</div>}
      </div>
    );
  };

  return (
    <div className="flex-1 min-h-0 overflow-auto p-3 space-y-3 text-sm text-gray-200">
      <label className="flex items-start gap-2 rounded border border-gray-800 bg-gray-900/50 px-3 py-2 cursor-pointer">
        <input
          type="checkbox"
          className="mt-0.5"
          checked={Boolean(root.merge_subscenes)}
          onChange={(e) => setMergeSubscenes(root.id, e.target.checked)}
        />
        <span>
          <span className="block font-medium text-white">Объединять подсцены «{title(root)}» для игроков</span>
          <span className="block text-xs text-gray-400">
            Игрок любой из этих сцен видит их все, объекты чужих — серыми. Общая настройка в «Настройках» — для всех сцен
            сразу, эта — только для этих подсцен.
          </span>
        </span>
      </label>
      <div className="grid gap-3 grid-cols-1 xl:grid-cols-2">
        {family.map((s) => (
          <div
            key={s.id}
            className={`rounded-lg border p-2 space-y-2 ${s.id === scene.id ? 'border-violet-500/60' : 'border-gray-800'}`}
          >
            <div className="flex items-center justify-between gap-2">
              <span className="truncate font-medium text-white">
                {s.parent_scene_id ? '↳ ' : ''}
                {title(s)}
              </span>
              <span className="shrink-0 text-[11px] text-gray-500">
                {(s.characters ?? []).map((c: any) => c.name).join(', ') || 'без героев'}
              </span>
            </div>
            {zone(s, 'public')}
            {zone(s, 'private')}
          </div>
        ))}
      </div>
    </div>
  );
}
