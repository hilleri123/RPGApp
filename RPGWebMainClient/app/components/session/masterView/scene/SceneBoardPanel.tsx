'use client';

import { useEffect, useMemo, useRef, useState } from 'react';
import { Trash2, X } from 'lucide-react';
import { Button } from '@/components/ui/button';
import { Input } from '@/components/ui/input';
import { useUrlTab } from '@/app/services/hooks/useUrlTab';
import type { SceneWorkspaceTab } from '@/app/services/stores/masterUi';
import { useSessionWebSocket } from '@/app/services/hooks/useSessionWebSocket';
import type { Location } from '@/app/services/types2';
import type { MapOverlay, Scene, SceneToken } from '@/app/services/types/session';
import { ExposureCard } from '../ExposureCard';
import { AudioPlayerPanel } from '../control/AudioPlayerPanel';
import ExcalidrawDynamic from '@/app/components/scenarios/dialogs/tabs/location/ExcalidrawDynamic';
import { SceneCanvasView, canvasOverlays, useTokenLooks } from './SceneCanvasView';
import {
  CreateCanvasDialog,
  GridDialog,
  LocationTree,
  MergeOverlayDialog,
  locationHasMap,
  locationTreeRows,
} from './CanvasDialogs';
import { useSessionScenarioApi } from '@/app/services/hooks/session/useSessionScenarioApi';
import { ScenarioProvider } from '@/app/components/scenarios/ScenarioContext';
import { LocationMapDialog } from '@/app/components/scenarios/dialogs/LocationMapDialog';
import { listenLocationMapSaved } from '@/app/components/scenarios/dialogs/locationMapSaved';
import { clearMapBaseline } from '@/app/components/scenarios/dialogs/locationMapBaseline';
import { SubscenesBoard, sceneFamily } from './SubscenesBoard';

const TABS: readonly SceneWorkspaceTab[] = ['canvas', 'location', 'exposures', 'music', 'subscenes'];

function treeLocations(rootId: string, locations: Location[]): Location[] {
  const children = new Map<string, Location[]>();
  for (const loc of locations) {
    const parent = loc.parent_location_id ? String(loc.parent_location_id) : '';
    const list = children.get(parent) ?? [];
    list.push(loc);
    children.set(parent, list);
  }
  const out: Location[] = [];
  const walk = (id: string) => {
    const loc = locations.find((item) => String(item.id) === id);
    if (!loc || out.some((item) => item.id === loc.id)) return;
    out.push(loc);
    for (const child of children.get(id) ?? []) walk(String(child.id));
  };
  walk(rootId);
  return out;
}

/** Верхний предок локации: от него строятся кнопки, чтобы из дочерней можно было вернуться. */
function rootLocationId(locationId: string, locations: Location[]): string {
  const byId = new Map(locations.map((loc) => [String(loc.id), loc]));
  let current = locationId;
  const visited = new Set<string>();
  while (current && !visited.has(current)) {
    visited.add(current);
    const parent = byId.get(current)?.parent_location_id;
    if (!parent || !byId.has(String(parent))) break;
    current = String(parent);
  }
  return current;
}

export function SceneBoardPanel({ sessionId, scene }: { sessionId: string; scene: Scene }) {
  const {
    scenes,
    locations,
    characters,
    npcs,
    items,
    session,
    mapOverlays,
    setSceneLocation,
    createSceneCanvases,
    deleteSceneCanvas,
    setShownCanvas,
    setPlayerCanvas,
    updateSceneCanvas,
    saveMapOverlay,
    deleteMapOverlay,
    mergeMapOverlay,
    setLocationMapGrid,
    applySceneExposure,
  } = useSessionWebSocket(sessionId);
  const [tab, setTab] = useUrlTab<SceneWorkspaceTab>(TABS, 'canvas', { paramName: 'sceneTab' });
  const hasSubscenes = useMemo(() => sceneFamily(scene, (scenes ?? []) as Scene[]).length > 1, [scene, scenes]);
  const [canvasId, setCanvasId] = useState<string | null>(null);
  const [maskId, setMaskId] = useState<string | null>(null);
  const overlaySave = useRef<ReturnType<typeof setTimeout> | null>(null);
  const [nameFilter, setNameFilter] = useState('');
  const [creating, setCreating] = useState(false);
  const [gridOpen, setGridOpen] = useState(false);
  const [merging, setMerging] = useState<MapOverlay | null>(null);
  const [deletingCanvas, setDeletingCanvas] = useState<string | null>(null);
  const [mapEditorId, setMapEditorId] = useState<string | null>(null);
  const { scenarioId, reloadSessionFields } = useSessionScenarioApi();
  const looks = useTokenLooks({ characters, npcs, items, players: session?.players ?? [] });

  useEffect(() => {
    if (!scenarioId) return;
    return listenLocationMapSaved((message) => {
      if (message.scenarioId !== scenarioId) return;
      reloadSessionFields(['locations']);
    });
  }, [reloadSessionFields, scenarioId]);
  const [locationFilter, setLocationFilter] = useState('');

  const rootId = useMemo(
    () => rootLocationId(String(scene.location?.id ?? ''), locations ?? []),
    [scene.location?.id, locations],
  );
  const tree = useMemo(() => treeLocations(rootId, locations ?? []), [rootId, locations]);
  const canvases = scene.canvases ?? [];
  const active = canvases.find((item) => item.id === (canvasId ?? scene.shown_canvas_id)) ?? canvases[0] ?? null;
  const activeLocation = (locations ?? []).find((loc) => String(loc.id) === String(active?.location_id)) ?? null;
  const overlays = canvasOverlays(active, mapOverlays ?? []);
  const treeRows = useMemo(() => locationTreeRows(locations ?? [], rootId || null), [locations, rootId]);
  const sceneLocation = (locations ?? []).find((loc) => String(loc.id) === String(scene.location?.id)) ?? scene.location ?? null;
  const sceneNeedsMap = Boolean(sceneLocation && !locationHasMap(sceneLocation)
    && !canvases.some((canvas) => String(canvas.location_id) === String(sceneLocation.id)));
  const onCanvas = new Set((active?.tokens ?? []).map((token) => String(token.entity_id)));
  const editing = overlays.find((item) => item.id === maskId) ?? null;

  const catalog = useMemo(() => {
    const bucket = (scene.containers ?? []).find((item) => String(item.location_id) === String(active?.location_id));
    const ids = new Set<string>([
      ...(bucket?.character_ids ?? []),
      ...(bucket?.public?.npc_ids ?? []),
      ...(bucket?.private?.npc_ids ?? []),
      ...(bucket?.public?.item_ids ?? []),
      ...(bucket?.private?.item_ids ?? []),
      ...(bucket?.public?.obstacle_ids ?? []),
      ...(bucket?.private?.obstacle_ids ?? []),
    ].map(String));
    const rows: { entity_type: SceneToken['entity_type']; entity_id: string; name: string }[] = [];
    for (const id of ids) {
      const character = (characters ?? []).find((item) => String(item.id) === id);
      if (character) rows.push({ entity_type: 'character', entity_id: id, name: character.name });
      const npc = (npcs ?? []).find((item) => String(item.id) === id);
      if (npc) rows.push({ entity_type: 'npc', entity_id: id, name: npc.name });
      const item = (items ?? []).find((entry) => String(entry.id) === id);
      if (item) rows.push({ entity_type: 'item', entity_id: id, name: item.name });
    }
    if (!rows.length) {
      for (const character of scene.characters ?? []) {
        rows.push({ entity_type: 'character', entity_id: String(character.id), name: character.name });
      }
    }
    return rows;
  }, [scene, active?.location_id, characters, npcs, items]);

  const moveToken = (index: number, next: { col: number; row: number; x: number; y: number }) => {
    if (!active) return;
    const tokens = (active.tokens ?? []).map((token, tokenIndex) => (
      tokenIndex === index ? { ...token, ...next } : token
    ));
    updateSceneCanvas(scene.id, active.id, { tokens });
  };

  const removeToken = (index: number) => {
    if (!active) return;
    updateSceneCanvas(scene.id, active.id, {
      tokens: (active.tokens ?? []).filter((_, tokenIndex) => tokenIndex !== index),
    });
  };

  const addToken = (entity_type: SceneToken['entity_type'], entity_id: string) => {
    if (!active) return;
    if ((active.tokens ?? []).some((token) => token.entity_id === entity_id)) return;
    updateSceneCanvas(scene.id, active.id, {
      tokens: [...(active.tokens ?? []), {
        entity_type, entity_id, col: 0, row: 0, span_w: 1, span_h: 1, x: 0.1, y: 0.1,
      }],
    });
  };

  const exposures = tree.flatMap((loc) =>
    (loc.scene_exposures ?? [])
      .filter((ex) => !nameFilter || (ex.name ?? '').toLowerCase().includes(nameFilter.toLowerCase()))
      .filter(() => !locationFilter || String(loc.id) === locationFilter)
      .map((ex) => ({ ex, loc })),
  );

  return (
    <div className="flex-1 min-h-0 flex flex-col">
      <div className="px-3 py-2 border-b border-gray-800 flex gap-2 flex-wrap">
        {([
          ['canvas', 'Холст'],
          ['location', 'Локация'],
          ['exposures', 'Экспозиции'],
          ['music', 'Музыка'],
          ...(hasSubscenes ? [['subscenes', 'Подсцены'] as const] : []),
        ] as const).map(([id, label]) => (
          <Button key={id} size="sm" variant={tab === id ? 'secondary' : 'outline'} onClick={() => setTab(id)}>
            {label}
          </Button>
        ))}
      </div>

      {tab === 'canvas' && (
        <div className="flex-1 min-h-0 flex">
          <div className="w-64 shrink-0 border-r border-gray-800 p-2 overflow-auto space-y-2 text-xs text-gray-200">
            <div className="text-gray-400">Холсты</div>
            {canvases.map((canvas) => (
              <div
                key={canvas.id}
                className={`group flex items-center gap-1 rounded px-2 py-1 ${canvas.id === active?.id ? 'bg-gray-800' : 'hover:bg-gray-900'}`}
              >
                <button type="button" className="flex-1 truncate text-left" onClick={() => setCanvasId(canvas.id)}>
                  {canvas.name || 'Холст'}
                  {canvas.id === scene.shown_canvas_id ? <span className="text-sky-300"> · стол</span> : null}
                </button>
                {deletingCanvas === canvas.id ? (
                  <>
                    <button
                      type="button"
                      className="rounded bg-red-800 px-1.5 text-[11px] text-white"
                      onClick={() => { deleteSceneCanvas(scene.id, canvas.id); setDeletingCanvas(null); if (canvasId === canvas.id) setCanvasId(null); }}
                    >
                      Удалить
                    </button>
                    <button type="button" className="text-gray-400 hover:text-white" title="Не удалять" onClick={() => setDeletingCanvas(null)}>
                      <X className="h-3.5 w-3.5" />
                    </button>
                  </>
                ) : (
                  <button
                    type="button"
                    className="text-gray-500 opacity-0 hover:text-red-400 group-hover:opacity-100"
                    title="Удалить холст вместе с его рисунками"
                    onClick={() => setDeletingCanvas(canvas.id)}
                  >
                    <Trash2 className="h-3.5 w-3.5" />
                  </button>
                )}
              </div>
            ))}
            {!canvases.length && <div className="text-gray-500">Холстов пока нет.</div>}
            <Button size="sm" variant={canvases.length ? 'outline' : 'default'} className="w-full justify-start" onClick={() => setCreating(true)}>
              + Холст
            </Button>
            {sceneNeedsMap && sceneLocation && scenarioId ? (
              <Button
                size="sm"
                variant="outline"
                className="w-full justify-start"
                title="У локации сцены нет карты: набросай её, потом сделай по ней холст"
                onClick={() => { clearMapBaseline(scenarioId, String(sceneLocation.id)); setMapEditorId(String(sceneLocation.id)); }}
              >
                Нарисовать карту «{sceneLocation.name}»
              </Button>
            ) : null}
            {active && (
              <>
                <div className="flex flex-wrap gap-1 pt-1">
                  <Button size="sm" variant="outline" disabled={active.id === scene.shown_canvas_id} onClick={() => setShownCanvas(scene.id, active.id)}>
                    {active.id === scene.shown_canvas_id ? 'Показан столу' : 'Показать столу'}
                  </Button>
                  <Button size="sm" variant="outline" disabled={!activeLocation} onClick={() => setGridOpen(true)}>
                    Сетка{active.grid_on ? ' · вкл' : ''}
                  </Button>
                </div>
                {(session?.players ?? []).some((player) => player.user?.id) ? <div className="text-gray-400">Кому показывать</div> : null}
                {(session?.players ?? []).filter((player) => player.user?.id).map((player) => (
                  <label key={player.user.id} className="block">
                    <span className="text-gray-400">{player.user.full_name || 'игрок'}</span>
                    <select
                      className="mt-1 w-full bg-gray-900 border border-gray-700 rounded px-1 py-1"
                      value={scene.player_canvas?.[player.user.id] ?? ''}
                      onChange={(event) => setPlayerCanvas(scene.id, player.user.id, event.target.value || null)}
                    >
                      <option value="">Как у стола</option>
                      {canvases.map((canvas) => (
                        <option key={canvas.id} value={canvas.id}>{canvas.name || 'Холст'}</option>
                      ))}
                    </select>
                  </label>
                ))}
                <div className="text-gray-400">Токены</div>
                {(active.tokens ?? []).map((token, index) => (
                  <div key={`${token.entity_id}-${index}`} className="flex items-center gap-1">
                    <span className="flex-1 truncate">{looks[String(token.entity_id)]?.name ?? token.entity_type}</span>
                    <select
                      className="bg-gray-900 border border-gray-700 rounded"
                      value={`${token.span_w}x${token.span_h}`}
                      onChange={(event) => {
                        const [spanW, spanH] = event.target.value.split('x').map(Number);
                        const tokens = (active.tokens ?? []).map((item, itemIndex) => (
                          itemIndex === index ? { ...item, span_w: spanW, span_h: spanH } : item
                        ));
                        updateSceneCanvas(scene.id, active.id, { tokens });
                      }}
                    >
                      <option>1x1</option>
                      <option>2x2</option>
                      <option>2x1</option>
                      <option>1x2</option>
                      <option>3x3</option>
                    </select>
                    <button type="button" className="text-gray-500 hover:text-red-400" title="Убрать с холста" onClick={() => removeToken(index)}>
                      <X className="h-3.5 w-3.5" />
                    </button>
                  </div>
                ))}
                {catalog.filter((row) => !onCanvas.has(row.entity_id)).map((row) => (
                  <button key={row.entity_id} className="block w-full text-left text-gray-400 hover:text-white" onClick={() => addToken(row.entity_type, row.entity_id)}>
                    + {row.name}
                  </button>
                ))}
                <div className="text-gray-400">Рисунки</div>
                {overlays.map((overlay) => (
                  <div key={overlay.id} className="flex items-center gap-1">
                    <input
                      type="checkbox"
                      title="Показывать игрокам"
                      checked={(active.mask_ids ?? []).includes(overlay.id)}
                      onChange={(event) => {
                        const mask_ids = event.target.checked
                          ? [...(active.mask_ids ?? []), overlay.id]
                          : (active.mask_ids ?? []).filter((id) => id !== overlay.id);
                        updateSceneCanvas(scene.id, active.id, { mask_ids });
                      }}
                    />
                    <button type="button" className="flex-1 truncate text-left hover:text-white" title="Редактировать" onClick={() => setMaskId(overlay.id)}>
                      {overlay.name || 'Рисунок'}
                    </button>
                    <button
                      type="button"
                      className="rounded border border-gray-700 px-1 text-[11px] text-gray-300 hover:text-white"
                      title="Влить рисунок в карту локации"
                      disabled={!activeLocation}
                      onClick={() => setMerging(overlay)}
                    >
                      Влить
                    </button>
                    <button type="button" className="text-gray-500 hover:text-red-400" title="Удалить рисунок" onClick={() => deleteMapOverlay(overlay.id)}>
                      <X className="h-3.5 w-3.5" />
                    </button>
                  </div>
                ))}
                <Button
                  size="sm"
                  variant="outline"
                  onClick={() => {
                    const overlay: MapOverlay = {
                      id: crypto.randomUUID(),
                      location_id: active.location_id,
                      canvas_id: active.id,
                      name: 'Рисунок',
                      scene: { elements: [], appState: {}, files: {} },
                    };
                    saveMapOverlay(overlay);
                    setMaskId(overlay.id);
                  }}
                >
                  Новый рисунок
                </Button>
              </>
            )}
          </div>
          <div className="flex-1 min-h-0">
            {active && activeLocation ? (
              <SceneCanvasView
                location={activeLocation}
                canvas={active}
                overlays={mapOverlays ?? []}
                looks={looks}
                editable
                onTokenMove={moveToken}
              />
            ) : (
              <div className="p-3 text-xs text-gray-500">
                {canvases.length ? 'Выбери холст.' : 'Холст строится по карте локации: «+ Холст».'}
              </div>
            )}
          </div>
        </div>
      )}

      {tab === 'subscenes' && <SubscenesBoard sessionId={sessionId} scene={scene} />}

      {tab === 'location' && (
        <div className="p-3 space-y-2 text-sm text-gray-200 overflow-auto">
          <div className="text-xs text-gray-400">Где сейчас сцена: {scene.location?.name ?? '—'}</div>
          <div className="max-w-md">
            <LocationTree
              rows={treeRows}
              isActive={(loc) => String(loc.id) === String(scene.location?.id)}
              onPick={(loc) => setSceneLocation(scene.id, String(loc.id))}
            />
          </div>
        </div>
      )}

      {tab === 'exposures' && (
        <div className="p-3 space-y-2 overflow-auto">
          <div className="flex gap-2">
            <Input value={nameFilter} onChange={(event) => setNameFilter(event.target.value)} placeholder="Имя" className="h-8" />
            <select className="bg-gray-900 border border-gray-700 rounded px-2 text-xs" value={locationFilter} onChange={(event) => setLocationFilter(event.target.value)}>
              <option value="">Все локации</option>
              {tree.map((loc) => <option key={String(loc.id)} value={String(loc.id)}>{loc.name}</option>)}
            </select>
          </div>
          <div className="flex flex-wrap gap-2">
            {exposures.map(({ ex, loc }) => (
              <ExposureCard
                key={`${loc.id}:${ex.id}`}
                ex={ex}
                scene_id={scene.id}
                location_id={String(loc.id)}
                sourceLabel={loc.name}
                applySceneExposure={applySceneExposure}
              />
            ))}
            {!exposures.length && <div className="text-xs text-gray-500">Экспозиций нет.</div>}
          </div>
        </div>
      )}

      {tab === 'music' && (
        <div className="flex-1 min-h-0 p-3">
          <AudioPlayerPanel sessionId={sessionId} />
        </div>
      )}

      {editing && (
        <div className="fixed inset-0 z-50 bg-black/70 flex flex-col">
          <div className="flex items-center gap-2 p-2 bg-gray-950">
            <Input
              value={editing.name}
              onChange={(event) => saveMapOverlay({ ...editing, name: event.target.value })}
              className="h-8 max-w-xs"
            />
            <Button size="sm" onClick={() => setMerging(editing)}>Влить в карту</Button>
            <Button size="sm" variant="destructive" onClick={() => { deleteMapOverlay(editing.id); setMaskId(null); }}>Удалить</Button>
            <Button size="sm" variant="outline" onClick={() => setMaskId(null)}>Закрыть</Button>
          </div>
          <div className="flex-1 min-h-0">
            <ExcalidrawDynamic
              initialData={{
                elements: editing.scene?.elements ?? [],
                appState: { ...(editing.scene?.appState ?? {}), collaborators: new Map() },
                files: editing.scene?.files ?? {},
              }}
              onChange={(elements: any, appState: any, files: any) => {
                if (overlaySave.current) clearTimeout(overlaySave.current);
                overlaySave.current = setTimeout(() => {
                  saveMapOverlay({
                    ...editing,
                    scene: { elements, appState: { ...appState, collaborators: undefined }, files },
                  });
                }, 400);
              }}
            />
          </div>
        </div>
      )}
      <CreateCanvasDialog
        open={creating}
        onClose={() => setCreating(false)}
        locations={locations ?? []}
        canvases={canvases}
        onCreate={(locationId) => createSceneCanvases(scene.id, locationId, false)}
        onCreateAll={tree.filter(locationHasMap).length > 1 ? () => createSceneCanvases(scene.id, undefined, true) : undefined}
      />

      {gridOpen && active && activeLocation ? (
        <GridDialog
          open
          onClose={() => setGridOpen(false)}
          location={activeLocation}
          canvas={active}
          overlays={mapOverlays ?? []}
          looks={looks}
          onApply={(grid, on) => {
            if (JSON.stringify(grid) !== JSON.stringify(activeLocation.map_grid ?? null)) {
              setLocationMapGrid(String(activeLocation.id), grid);
            }
            if (on !== active.grid_on) updateSceneCanvas(scene.id, active.id, { grid_on: on });
          }}
        />
      ) : null}

      <MergeOverlayDialog
        overlay={merging}
        location={merging ? ((locations ?? []).find((loc) => String(loc.id) === String(merging.location_id)) ?? null) : null}
        onClose={() => setMerging(null)}
        onMerge={(overlay) => {
          mergeMapOverlay(overlay.id);
          if (maskId === overlay.id) setMaskId(null);
        }}
      />

      {mapEditorId && scenarioId ? (
        <ScenarioProvider scenarioId={scenarioId}>
          <LocationMapDialog
            open
            live
            initialTab="map-excalidraw"
            scenarioId={scenarioId}
            locationId={mapEditorId}
            onClose={() => setMapEditorId(null)}
            onSaved={() => reloadSessionFields(['locations'])}
          />
        </ScenarioProvider>
      ) : null}
    </div>
  );
}
