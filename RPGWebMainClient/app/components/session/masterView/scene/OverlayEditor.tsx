'use client';

import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { CaptureUpdateAction } from '@excalidraw/excalidraw';
// Типы Excalidraw в этой версии не экспортируются по старому пути.
type ExcalidrawImperativeAPI = any;
import { Button } from '@/components/ui/button';
import { Input } from '@/components/ui/input';
import ExcalidrawDynamic from '@/app/components/scenarios/dialogs/tabs/location/ExcalidrawDynamic';
import {
  MAP_CANVAS_FRAME_ID,
  MAP_CANVAS_UNDERLAY_FILE_ID,
  constrainSceneToCanvas,
  isMapCanvasHelperElement,
} from '@/app/components/common/map/excalidrawCanvasBounds';
import { DEFAULT_MAP_HEIGHT, DEFAULT_MAP_WIDTH } from '@/app/components/common/map/mapCanvasUtils';
import type { Location } from '@/app/services/types2';
import type { MapOverlay } from '@/app/services/types/session';

type DrawingScene = NonNullable<MapOverlay['scene']>;

/** Элементы карты под рисунком: только для глаз, в рисунок не попадают. */
const BASE_PREFIX = '__overlay_base__:';
const isBase = (el: { id?: string } | null | undefined) => String(el?.id ?? '').startsWith(BASE_PREFIX);

const UNDERLAY_MIME = new Set(['image/png', 'image/jpeg', 'image/gif', 'image/webp', 'image/svg+xml', 'image/bmp', 'image/avif']);

/** Что из сцены редактора — сам рисунок: без рамки, подложки и элементов карты. */
function ownScene(elements: readonly any[], files: Record<string, any> | undefined): DrawingScene {
  const own = elements.filter((el) => !isMapCanvasHelperElement(el) && !isBase(el));
  const used = new Set(own.map((el: any) => el.fileId).filter(Boolean));
  const keep: Record<string, any> = {};
  for (const [id, file] of Object.entries(files ?? {})) {
    if (used.has(id)) keep[id] = file;
  }
  return { elements: own, appState: { viewBackgroundColor: '#ffffff' }, files: keep };
}

/**
 * Рисунок поверх карты холста. Карта лежит подложкой: картинка и прежний рисунок
 * локации видны бледнее и заперты, рисовать можно только своё.
 *
 * «Живой рисунок» — каждый штрих сразу у игроков. Без него игроки, которым рисунок
 * показан, видят прежнюю версию, пока мастер не нажмёт «Показать изменения» или не закроет редактор.
 */
export function OverlayEditor({
  overlay,
  location,
  shown,
  onShownChange,
  onSave,
  onRename,
  onMerge,
  onDelete,
  onClose,
}: {
  overlay: MapOverlay;
  location: Location | null;
  shown: boolean;
  onShownChange: (shown: boolean) => void;
  onSave: (scene: DrawingScene) => void;
  /** Имя уходит вместе с последней отправленной версией рисунка, чтобы не затереть свежие штрихи. */
  onRename: (name: string, scene: DrawingScene) => void;
  onMerge: () => void;
  onDelete: () => void;
  onClose: () => void;
}) {
  const [live, setLive] = useState(false);
  const [name, setName] = useState(overlay.name ?? '');
  const [held, setHeld] = useState(false);
  const pending = useRef<DrawingScene | null>(null);
  const timer = useRef<ReturnType<typeof setTimeout> | null>(null);
  const apiRef = useRef<ExcalidrawImperativeAPI | null>(null);
  const underlay = useRef<{ dataURL: string; mimeType: string; created: number } | null>(null);
  const lastSent = useRef<string>(JSON.stringify(overlay.scene?.elements ?? []));
  const sentScene = useRef<DrawingScene>(overlay.scene ?? { elements: [], appState: {}, files: {} });

  const canvasW = location?.map_width || DEFAULT_MAP_WIDTH;
  const canvasH = location?.map_height || DEFAULT_MAP_HEIGHT;

  const base = useMemo(() => {
    const json = (location?.excalidraw_map_json ?? {}) as any;
    const elements = (json.elements ?? [])
      .filter((el: any) => el && !el.isDeleted && !isMapCanvasHelperElement(el))
      .map((el: any) => ({
        ...el,
        id: `${BASE_PREFIX}${el.id}`,
        locked: true,
        opacity: Math.round((el.opacity ?? 100) * 0.55),
        groupIds: [],
        boundElements: null,
        containerId: null,
      }));
    return { elements, files: (json.files ?? {}) as Record<string, any> };
  }, [location?.excalidraw_map_json]);

  const initialData = useMemo(() => {
    const own = (overlay.scene?.elements ?? []).filter((el: any) => !isMapCanvasHelperElement(el) && !isBase(el));
    const { elements } = constrainSceneToCanvas([...base.elements, ...own], canvasW, canvasH, null);
    return {
      elements,
      appState: { viewBackgroundColor: '#ffffff', theme: 'light', collaborators: new Map() },
      files: { ...base.files, ...(overlay.scene?.files ?? {}) },
    };
    // Редактор берёт начальную сцену один раз: дальше рисунок живёт в нём.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [overlay.id]);

  const send = useCallback((scene: DrawingScene) => {
    const key = JSON.stringify(scene.elements ?? []);
    pending.current = null;
    setHeld(false);
    if (key === lastSent.current) return;
    lastSent.current = key;
    sentScene.current = scene;
    onSave(scene);
  }, [onSave]);

  const flush = useCallback(() => {
    if (timer.current) clearTimeout(timer.current);
    timer.current = null;
    if (pending.current) send(pending.current);
  }, [send]);

  const canSendNow = !shown || live;

  const onChange = useCallback((elements: readonly any[], _appState: any, files: any) => {
    const scene = ownScene(elements, files);
    if (JSON.stringify(scene.elements) === lastSent.current) return;
    pending.current = scene;
    if (timer.current) clearTimeout(timer.current);
    if (!canSendNow) {
      setHeld(true);
      return;
    }
    timer.current = setTimeout(flush, live ? 120 : 400);
  }, [canSendNow, flush, live]);

  // Включили «живой» или убрали рисунок от игроков — накопленное уходит сразу.
  useEffect(() => {
    if (canSendNow) flush();
  }, [canSendNow, flush]);

  useEffect(() => () => {
    if (timer.current) clearTimeout(timer.current);
  }, []);

  const pushUnderlay = useCallback((api: ExcalidrawImperativeAPI) => {
    const file = underlay.current;
    try {
      if (file) {
        api.addFiles([{ id: MAP_CANVAS_UNDERLAY_FILE_ID as any, dataURL: file.dataURL as any, mimeType: file.mimeType as any, created: file.created }]);
      }
      const { elements, changed } = constrainSceneToCanvas(
        api.getSceneElements() as any[],
        canvasW,
        canvasH,
        file ? MAP_CANVAS_UNDERLAY_FILE_ID : null,
      );
      if (changed) api.updateScene({ elements: elements as any, captureUpdate: CaptureUpdateAction.NEVER });
    } catch {
      /* подложка — не главное, без неё рисовать всё равно можно */
    }
  }, [canvasW, canvasH]);

  useEffect(() => {
    const url = location?.map_url;
    if (!url) return;
    let cancelled = false;
    void (async () => {
      try {
        const response = await fetch(url);
        if (!response.ok) return;
        const blob = await response.blob();
        const dataURL = await new Promise<string>((resolve, reject) => {
          const reader = new FileReader();
          reader.onload = () => resolve(String(reader.result || ''));
          reader.onerror = () => reject(reader.error);
          reader.readAsDataURL(blob);
        });
        const mime = (blob.type || dataURL.slice(5, dataURL.indexOf(';'))).toLowerCase().replace('image/jpg', 'image/jpeg');
        if (cancelled || !dataURL.startsWith('data:image/') || !UNDERLAY_MIME.has(mime)) return;
        underlay.current = { dataURL, mimeType: mime, created: Date.now() };
        if (apiRef.current) pushUnderlay(apiRef.current);
      } catch {
        /* нет картинки — рисуем по белому */
      }
    })();
    return () => { cancelled = true; };
  }, [location?.map_url, pushUnderlay]);

  const onApi = useCallback((api: ExcalidrawImperativeAPI) => {
    apiRef.current = api;
    pushUnderlay(api);
    try {
      const frame = (api.getSceneElements() as any[]).find((el) => el.id === MAP_CANVAS_FRAME_ID);
      if (frame) api.scrollToContent(frame, { fitToViewport: true, viewportZoomFactor: 0.9 });
    } catch {
      /* ignore */
    }
  }, [pushUnderlay]);

  const close = () => { flush(); onClose(); };

  return (
    <div className="fixed inset-0 z-50 bg-black/70 flex flex-col">
      <div className="flex flex-wrap items-center gap-3 p-2 bg-gray-950 text-sm text-gray-200">
        <Input
          value={name}
          onChange={(event) => { setName(event.target.value); onRename(event.target.value, sentScene.current); }}
          className="h-8 max-w-xs"
        />
        <label className="flex items-center gap-1.5" title="Рисунок поверх карты у игроков">
          <input type="checkbox" checked={shown} onChange={(event) => onShownChange(event.target.checked)} />
          Показывать игрокам
        </label>
        <label className="flex items-center gap-1.5" title="Каждое изменение сразу видно игрокам">
          <input type="checkbox" checked={live} onChange={(event) => setLive(event.target.checked)} />
          Живой рисунок
        </label>
        {held ? (
          <Button size="sm" variant="secondary" onClick={flush} title="Игроки пока видят прежнюю версию">
            Показать изменения
          </Button>
        ) : null}
        <div className="ml-auto flex gap-2">
          <Button size="sm" onClick={() => { flush(); onMerge(); }}>Влить в карту</Button>
          <Button size="sm" variant="destructive" onClick={onDelete}>Удалить</Button>
          <Button size="sm" variant="outline" onClick={close}>Закрыть</Button>
        </div>
      </div>
      <div className="flex-1 min-h-0 bg-white">
        <ExcalidrawDynamic
          key={overlay.id}
          theme="light"
          initialData={initialData as any}
          onChange={onChange as any}
          excalidrawAPI={onApi}
        />
      </div>
    </div>
  );
}
