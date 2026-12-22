'use client';

import React, { useMemo } from 'react';
import type { Location } from '@/app/services/types2';
import type { MapOverlay, Scene, SceneCanvasBoard, SceneToken } from '@/app/services/types/session';
import MapViewerPure, { type BoardToken } from '@/app/components/session/common/MapViewerPure';
import { characterLook, isLightColor, npcLook } from '@/app/components/common/squares/entityLook';
import { TYPE_COLORS, TYPE_ICONS } from '@/lib/constants';

export function locationWithMasks(location: Location, masks: MapOverlay[]): Location {
  if (!masks.length) return location;
  const base = (location.excalidraw_map_json ?? { elements: [], appState: {}, files: {} }) as any;
  const elements = [...(base.elements ?? [])];
  const files = { ...(base.files ?? {}) };
  for (const mask of masks) {
    for (const el of mask.scene?.elements ?? []) {
      elements.push({ ...el, id: `${mask.id}:${el.id}` });
    }
    Object.assign(files, mask.scene?.files ?? {});
  }
  return { ...location, excalidraw_map_json: { ...base, elements, files } };
}

/** Как токен выглядит: тот же цвет и значок, что у квадрата сущности на сцене. */
export type TokenLook = { name: string; color: string; icon: React.ReactNode; dark: boolean };

const FALLBACK_COLOR: Record<SceneToken['entity_type'], string> = {
  character: TYPE_COLORS.character,
  npc: TYPE_COLORS.npc,
  item: TYPE_COLORS.item,
  obstacle: TYPE_COLORS.obstacle,
};

/** Внешний вид токенов по id сущности: персонажи цветом своего игрока, NPC по тегам. */
export function useTokenLooks({
  characters,
  npcs,
  items,
  players,
}: {
  characters?: any[] | null;
  npcs?: any[] | null;
  items?: any[] | null;
  players?: any[] | null;
}): Record<string, TokenLook> {
  return useMemo(() => {
    const looks: Record<string, TokenLook> = {};
    const colorOf = (characterId: string) => {
      const player = (players ?? []).find(
        (p: any) => String(p?.character_id ?? p?.character?.id ?? '') === characterId,
      );
      return player?.color ?? null;
    };
    for (const character of characters ?? []) {
      if (!character?.id) continue;
      const id = String(character.id);
      const look = characterLook(character, colorOf(id));
      looks[id] = { name: character.name ?? '', color: look.color, icon: look.icon, dark: isLightColor(look.color) };
    }
    for (const npc of npcs ?? []) {
      if (!npc?.id) continue;
      const look = npcLook(npc);
      looks[String(npc.id)] = { name: npc.name ?? '', color: look.color, icon: look.icon, dark: isLightColor(look.color) };
    }
    for (const item of items ?? []) {
      if (!item?.id) continue;
      const Icon = TYPE_ICONS.item;
      looks[String(item.id)] = {
        name: item.name ?? '',
        color: TYPE_COLORS.item,
        icon: item.icon_url
          // eslint-disable-next-line @next/next/no-img-element
          ? <img src={item.icon_url} alt={item.name ?? ''} className="w-full h-full object-contain" />
          : <Icon className="w-full h-full" color="#ffffff" />,
        dark: false,
      };
    }
    return looks;
  }, [characters, npcs, items, players]);
}

export function assignedCanvas(scene: Scene | null | undefined, userId?: string | null): SceneCanvasBoard | null {
  const boards = scene?.canvases ?? [];
  const own = userId ? scene?.player_canvas?.[userId] : undefined;
  const preferred = own || scene?.shown_canvas_id;
  if (!preferred) return boards[0] ?? null;
  return boards.find((item) => String(item.id) === String(preferred)) ?? boards[0] ?? null;
}

/** Холсты, которые сейчас видит хоть кто-то из игроков, и кто именно. */
export function canvasesShownToPlayers(
  scene: Scene | null | undefined,
  players: { user?: { id?: string | null; full_name?: string | null } | null }[],
): { canvas: SceneCanvasBoard; who: string[] }[] {
  const out = new Map<string, { canvas: SceneCanvasBoard; who: string[] }>();
  const table = assignedCanvas(scene, null);
  if (table) out.set(table.id, { canvas: table, who: [] });
  for (const player of players) {
    const userId = player.user?.id;
    if (!userId) continue;
    const canvas = assignedCanvas(scene, userId);
    if (!canvas) continue;
    const row = out.get(canvas.id) ?? { canvas, who: [] };
    row.who.push(player.user?.full_name || 'игрок');
    out.set(canvas.id, row);
  }
  return [...out.values()].filter((row) => row.who.length || row.canvas.id === table?.id);
}

export function canvasMapLocation(
  canvas: SceneCanvasBoard | null | undefined,
  locations?: Location[] | null,
): Location | null {
  if (!canvas) return null;
  const embedded = canvas.location ?? null;
  if (embedded && String(embedded.id ?? '') === String(canvas.location_id)) return embedded;
  return (locations ?? []).find((item) => String(item.id) === String(canvas.location_id)) ?? embedded;
}

/** Рисунки холста. Старые, сделанные до привязки к холсту, остаются при своей локации. */
export function canvasOverlays(canvas: SceneCanvasBoard | null | undefined, overlays: MapOverlay[]): MapOverlay[] {
  if (!canvas) return [];
  return overlays.filter((item) => (
    item.canvas_id ? item.canvas_id === canvas.id : item.location_id === canvas.location_id
  ));
}

export function SceneCanvasView({
  location,
  canvas,
  overlays,
  looks,
  editable,
  mapGrid,
  gridOn,
  onTokenMove,
}: {
  location: Location;
  canvas: SceneCanvasBoard;
  overlays: MapOverlay[];
  looks: Record<string, TokenLook>;
  editable?: boolean;
  /** Сетка вместо сохранённой: окно настройки показывает её, пока мастер крутит числа. */
  mapGrid?: Location['map_grid'];
  gridOn?: boolean;
  onTokenMove?: (index: number, next: { col: number; row: number; x: number; y: number }) => void;
}) {
  const masks = useMemo(() => {
    const enabled = new Set(canvas.mask_ids ?? []);
    return canvasOverlays(canvas, overlays).filter((item) => enabled.has(item.id));
  }, [canvas, overlays]);
  const shown = useMemo(() => locationWithMasks(location, masks), [location, masks]);
  const tokens: BoardToken[] = (canvas.tokens ?? []).map((token) => {
    const look = looks[String(token.entity_id)];
    return {
      id: `${token.entity_type}:${token.entity_id}`,
      name: look?.name ?? '',
      color: look?.color ?? FALLBACK_COLOR[token.entity_type] ?? '#334155',
      icon: look?.icon,
      dark: look?.dark ?? false,
      col: token.col,
      row: token.row,
      span_w: token.span_w,
      span_h: token.span_h,
      x: token.x,
      y: token.y,
    };
  });

  return (
    <MapViewerPure
      location={shown}
      interactive
      dimHidden={editable}
      boardTokens={tokens}
      mapGrid={mapGrid ?? location.map_grid}
      gridOn={gridOn ?? canvas.grid_on}
      tokensEditable={editable}
      onTokenMove={onTokenMove}
    />
  );
}
