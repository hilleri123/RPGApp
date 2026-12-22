'use client';

import { useEffect, useMemo, useState } from 'react';
import { Map as MapIcon } from 'lucide-react';
import { Button } from '@/components/ui/button';
import { Input } from '@/components/ui/input';
import { Dialog, DialogContent, DialogFooter, DialogHeader, DialogTitle } from '@/components/ui/dialog';
import type { Location } from '@/app/services/types2';
import type { MapOverlay, SceneCanvasBoard } from '@/app/services/types/session';
import MapViewerPure from '@/app/components/session/common/MapViewerPure';
import { locationWithMasks } from './SceneCanvasView';
import { DEFAULT_MAP_HEIGHT, DEFAULT_MAP_WIDTH } from '@/app/components/common/map/mapCanvasUtils';
import { cn } from '@/lib/utils';

export type MapGrid = NonNullable<Location['map_grid']>;

/** Есть ли у локации карта: картинка или нарисованное. Пустой лист картой не считается. */
export function locationHasMap(loc: Location | null | undefined): boolean {
  return Boolean(loc && (loc.map_url || loc.excalidraw_map_json?.elements?.length));
}

type TreeRow = { loc: Location; depth: number };

/** Локации деревом: корни — те, чей родитель не виден; дети с отступом под родителем. */
export function locationTreeRows(locations: Location[], rootId?: string | null): TreeRow[] {
  const ids = new Set(locations.map((loc) => String(loc.id)));
  const children = new Map<string, Location[]>();
  for (const loc of locations) {
    const parent = loc.parent_location_id && ids.has(String(loc.parent_location_id)) ? String(loc.parent_location_id) : '';
    const list = children.get(parent) ?? [];
    list.push(loc);
    children.set(parent, list);
  }
  const rows: TreeRow[] = [];
  const seen = new Set<string>();
  const walk = (loc: Location, depth: number) => {
    const id = String(loc.id);
    if (seen.has(id)) return;
    seen.add(id);
    rows.push({ loc, depth });
    for (const child of children.get(id) ?? []) walk(child, depth + 1);
  };
  const roots = rootId ? locations.filter((loc) => String(loc.id) === rootId) : (children.get('') ?? []);
  for (const root of roots) walk(root, 0);
  return rows;
}

export function LocationTree({
  rows,
  isActive,
  isDisabled,
  note,
  onPick,
}: {
  rows: TreeRow[];
  isActive?: (loc: Location) => boolean;
  isDisabled?: (loc: Location) => boolean;
  note?: (loc: Location) => string | null;
  onPick: (loc: Location) => void;
}) {
  return (
    <div className="space-y-0.5">
      {rows.map(({ loc, depth }) => {
        const disabled = isDisabled?.(loc) ?? false;
        const active = isActive?.(loc) ?? false;
        const hasMap = locationHasMap(loc);
        const hint = note?.(loc);
        return (
          <button
            key={String(loc.id)}
            type="button"
            disabled={disabled}
            onClick={() => onPick(loc)}
            style={{ paddingLeft: `${0.5 + depth * 1.1}rem` }}
            className={cn(
              'flex w-full items-center gap-2 rounded py-1 pr-2 text-left text-sm',
              active ? 'bg-sky-800/60 text-white' : 'hover:bg-gray-800',
              disabled && 'cursor-not-allowed opacity-40 hover:bg-transparent',
            )}
          >
            {depth > 0 ? <span className="text-gray-600">└</span> : null}
            <span className="truncate">{loc.name}</span>
            {hasMap ? <MapIcon className="h-3.5 w-3.5 shrink-0 text-emerald-400" aria-label="есть карта" /> : null}
            {hint ? <span className="ml-auto shrink-0 text-[10px] text-gray-400">{hint}</span> : null}
          </button>
        );
      })}
    </div>
  );
}

export function CreateCanvasDialog({
  open,
  onClose,
  locations,
  canvases,
  onCreate,
  onCreateAll,
}: {
  open: boolean;
  onClose: () => void;
  locations: Location[];
  canvases: SceneCanvasBoard[];
  onCreate: (locationId: string) => void;
  onCreateAll?: () => void;
}) {
  const rows = useMemo(() => locationTreeRows(locations), [locations]);
  const withCanvas = new Set(canvases.map((canvas) => String(canvas.location_id)));
  return (
    <Dialog open={open} onOpenChange={(next) => { if (!next) onClose(); }}>
      <DialogContent className="bg-gray-900">
        <DialogHeader>
          <DialogTitle>Новый холст</DialogTitle>
        </DialogHeader>
        <div className="text-xs text-gray-400">
          Холст строится по карте локации. Локации с картой отмечены значком; без карты холст не создаётся.
        </div>
        <div className="max-h-[60vh] overflow-auto">
          <LocationTree
            rows={rows}
            isDisabled={(loc) => !locationHasMap(loc)}
            note={(loc) => (withCanvas.has(String(loc.id)) ? 'уже есть холст' : null)}
            onPick={(loc) => { onCreate(String(loc.id)); onClose(); }}
          />
        </div>
        {onCreateAll ? (
          <DialogFooter>
            <Button variant="outline" size="sm" onClick={() => { onCreateAll(); onClose(); }}>
              Холст на каждую карту сцены
            </Button>
          </DialogFooter>
        ) : null}
      </DialogContent>
    </Dialog>
  );
}

/** Размер карты в точках: заданный у локации, иначе по самой картинке. */
export function useMapSize(location: Location | null | undefined): { w: number; h: number } | null {
  const [natural, setNatural] = useState<{ w: number; h: number } | null>(null);
  const url = location?.map_url ?? null;
  useEffect(() => {
    setNatural(null);
    if (!url || (location?.map_width && location?.map_height)) return;
    const img = new Image();
    img.onload = () => setNatural({ w: img.naturalWidth, h: img.naturalHeight });
    img.src = url;
    return () => { img.onload = null; };
  }, [url, location?.map_width, location?.map_height]);
  if (location?.map_width && location?.map_height) return { w: location.map_width, h: location.map_height };
  if (natural) return natural;
  if (location?.excalidraw_map_json?.elements?.length) return { w: DEFAULT_MAP_WIDTH, h: DEFAULT_MAP_HEIGHT };
  return null;
}

export function defaultGrid(location: Location, size?: { w: number; h: number } | null): MapGrid {
  if (location.map_grid) return location.map_grid;
  const w = size?.w || location.map_width || DEFAULT_MAP_WIDTH;
  const h = size?.h || location.map_height || DEFAULT_MAP_HEIGHT;
  return { cols: 10, rows: Math.max(1, Math.round((10 * h) / w)), origin_x: 0, origin_y: 0, cell_w: Math.round(w / 10), cell_h: Math.round(w / 10) };
}

/**
 * Сетка делит саму карту: меняешь колонки — меняется ширина клетки, и наоборот.
 * Сдвиг уменьшает место под клетки.
 */
export function linkGrid(grid: MapGrid, key: keyof MapGrid, value: number, size: { w: number; h: number } | null): MapGrid {
  const next = { ...grid, [key]: value };
  if (!size || !Number.isFinite(value) || value <= 0) return next;
  const spanW = Math.max(1, size.w - next.origin_x);
  const spanH = Math.max(1, size.h - next.origin_y);
  if (key === 'cols') next.cell_w = Math.max(1, Math.round(spanW / value));
  if (key === 'cell_w') next.cols = Math.max(1, Math.floor(spanW / value));
  if (key === 'rows') next.cell_h = Math.max(1, Math.round(spanH / value));
  if (key === 'cell_h') next.rows = Math.max(1, Math.floor(spanH / value));
  if (key === 'origin_x') next.cols = Math.max(1, Math.floor(spanW / next.cell_w));
  if (key === 'origin_y') next.rows = Math.max(1, Math.floor(spanH / next.cell_h));
  return next;
}

/** Окно сетки: только карта и сетка поверх, без токенов. */
export function GridDialog({
  open,
  onClose,
  location,
  initialOn = true,
  showToggle = true,
  onApply,
}: {
  open: boolean;
  onClose: () => void;
  /** Карта для предпросмотра (на холсте — уже с показанными рисунками). */
  location: Location;
  initialOn?: boolean;
  /** На холсте сетку можно включить и выключить; в подготовке она просто сохраняется у карты. */
  showToggle?: boolean;
  onApply: (grid: MapGrid, on: boolean) => void;
}) {
  const size = useMapSize(location);
  const [grid, setGrid] = useState<MapGrid>(() => defaultGrid(location, size));
  const [on, setOn] = useState(initialOn);
  const field = (key: keyof MapGrid, label: string) => (
    <label className="text-xs text-gray-300">
      {label}
      <Input
        className="h-8 mt-1"
        type="number"
        min={key.startsWith('origin') ? 0 : 1}
        value={grid[key]}
        onChange={(event) => setGrid(linkGrid(grid, key, Number(event.target.value), size))}
      />
    </label>
  );
  return (
    <Dialog open={open} onOpenChange={(next) => { if (!next) onClose(); }}>
      <DialogContent className="bg-gray-900">
        <DialogHeader>
          <DialogTitle>Сетка: {location.name}</DialogTitle>
        </DialogHeader>
        <div className="flex gap-4">
          <div className="flex-1 h-[60vh] min-w-0 overflow-hidden rounded border border-gray-700">
            <MapViewerPure location={location} dimHidden mapGrid={grid} gridOn={on || !showToggle} className="h-full w-full" />
          </div>
          <div className="w-56 shrink-0 space-y-2">
            <div className="text-xs text-gray-400">
              Карта: {size ? `${size.w} × ${size.h}` : 'размер неизвестен'}
            </div>
            {showToggle ? (
              <label className="flex items-center gap-2 text-sm">
                <input type="checkbox" checked={on} onChange={(event) => setOn(event.target.checked)} />
                Показывать сетку на холсте
              </label>
            ) : null}
            <div className="grid grid-cols-2 gap-2">
              {field('cols', 'Колонки')}
              {field('rows', 'Ряды')}
              {field('cell_w', 'Клетка X')}
              {field('cell_h', 'Клетка Y')}
              {field('origin_x', 'Сдвиг X')}
              {field('origin_y', 'Сдвиг Y')}
            </div>
            <div className="text-[11px] text-gray-500">
              Колонки и ширина клетки связаны: сетка делит карту целиком. Сетка хранится у карты и общая для всех её холстов.
            </div>
          </div>
        </div>
        <DialogFooter>
          <Button variant="outline" onClick={onClose}>Отмена</Button>
          <Button onClick={() => { onApply(grid, on); onClose(); }}>Применить</Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}

export function MergeOverlayDialog({
  overlay,
  location,
  onClose,
  onMerge,
}: {
  overlay: MapOverlay | null;
  location: Location | null;
  onClose: () => void;
  onMerge: (overlay: MapOverlay) => void;
}) {
  const after = useMemo(
    () => (overlay && location ? locationWithMasks(location, [overlay]) : null),
    [overlay, location],
  );
  if (!overlay || !location || !after) return null;
  return (
    <Dialog open onOpenChange={(next) => { if (!next) onClose(); }}>
      <DialogContent className="bg-gray-900">
        <DialogHeader>
          <DialogTitle>Влить «{overlay.name || 'Рисунок'}» в карту «{location.name}»?</DialogTitle>
        </DialogHeader>
        <div className="text-xs text-gray-400">
          Рисунок станет частью карты локации и исчезнет из списка рисунков. Отменить это нельзя.
        </div>
        <div className="grid grid-cols-2 gap-3">
          <div>
            <div className="mb-1 text-xs text-gray-400">Сейчас</div>
            <div className="h-[55vh] overflow-hidden rounded border border-gray-700">
              <MapViewerPure location={location} dimHidden className="h-full w-full" />
            </div>
          </div>
          <div>
            <div className="mb-1 text-xs text-gray-400">После</div>
            <div className="h-[55vh] overflow-hidden rounded border border-gray-700">
              <MapViewerPure location={after} dimHidden className="h-full w-full" />
            </div>
          </div>
        </div>
        <DialogFooter>
          <Button variant="outline" onClick={onClose}>Отмена</Button>
          <Button onClick={() => { onMerge(overlay); onClose(); }}>Влить</Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}
