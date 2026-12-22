'use client';

import { useMemo } from 'react';
import { Eye, EyeOff } from 'lucide-react';
import { HoverCard, HoverCardContent, HoverCardTrigger } from '@/components/ui/hover-card';
import type { Location } from '@/app/services/types2';
import type { MapOverlay, SceneCanvasBoard } from '@/app/services/types/session';
import { LocationMapThumb } from '@/app/components/scenarios/cards/LocationMapThumb';
import { SceneCanvasView, canvasOverlays, locationWithMasks, type TokenLook } from './SceneCanvasView';
import { LocationCard, type Who } from './LocationTreeTab';
import { cn } from '@/lib/utils';

function shapes(count: number): string {
  const tail = count % 10;
  const teen = count % 100 >= 11 && count % 100 <= 14;
  const word = teen || tail === 0 || tail >= 5 ? 'фигур' : tail === 1 ? 'фигура' : 'фигуры';
  return `${count} ${word}`;
}

/**
 * Строка холста в списке: маленький вид холста, пометки «у стола» и «локация сцены»,
 * а при наведении — карточка локации с самим холстом, фишками и рисунками.
 */
export function CanvasListRow({
  canvas,
  location,
  overlays,
  looks,
  active,
  atTable,
  sceneLocation,
  onPick,
  children,
}: {
  canvas: SceneCanvasBoard;
  location: Location | null;
  overlays: MapOverlay[];
  looks: Record<string, TokenLook>;
  active: boolean;
  atTable: boolean;
  sceneLocation: boolean;
  onPick: () => void;
  children?: React.ReactNode;
}) {
  const drawings = useMemo(() => canvasOverlays(canvas, overlays), [canvas, overlays]);
  const shownIds = useMemo(() => new Set(canvas.mask_ids ?? []), [canvas.mask_ids]);
  const shown = useMemo(() => drawings.filter((item) => shownIds.has(item.id)), [drawings, shownIds]);
  const thumb = useMemo(() => (location ? locationWithMasks(location, shown) : null), [location, shown]);
  const who: Who[] = (canvas.tokens ?? []).map((token) => ({ id: String(token.entity_id), kind: token.entity_type }));
  const name = canvas.name || 'Холст';

  return (
    <div className={cn('group flex items-center gap-2 rounded px-1.5 py-1', active ? 'bg-gray-800' : 'hover:bg-gray-900')}>
      <HoverCard openDelay={250} closeDelay={80}>
        <HoverCardTrigger asChild>
          <button type="button" className="flex min-w-0 flex-1 items-center gap-2 text-left" onClick={onPick}>
            <span className="relative h-9 w-9 shrink-0 overflow-hidden rounded bg-gray-950">
              {thumb ? (
                <span className="block origin-top-left scale-75">
                  <LocationMapThumb location={thumb as any} />
                </span>
              ) : null}
            </span>
            <span className="min-w-0 flex-1">
              <span className="block truncate">{name}</span>
              <span className="block truncate text-[10px] text-gray-400">
                {atTable ? <span className="text-sky-300">у стола</span> : null}
                {atTable && sceneLocation ? ' · ' : null}
                {sceneLocation ? <span className="text-emerald-300">локация сцены</span> : null}
                {!atTable && !sceneLocation && location && location.name !== name ? location.name : null}
                {!location ? 'локации нет' : null}
              </span>
            </span>
          </button>
        </HoverCardTrigger>
        {location ? (
          <HoverCardContent side="right" align="start" className="w-96 border-gray-700 bg-gray-900 p-3">
            <LocationCard
              loc={location}
              who={who}
              looks={looks}
              empty="Фишек на холсте нет."
              map={(
                <div className="space-y-1">
                  {name !== location.name ? <div className="text-xs text-gray-400">Холст «{name}»</div> : null}
                  <div className="h-48 overflow-hidden rounded border border-gray-700">
                    <SceneCanvasView location={location} canvas={canvas} overlays={overlays} looks={looks} />
                  </div>
                </div>
              )}
            >
              <div>
                <div className="mb-1 text-[11px] uppercase tracking-wide text-gray-500">
                  Рисунки: {drawings.length}{drawings.length ? `, игрокам показано ${shown.length}` : ''}
                </div>
                {drawings.length ? (
                  <ul className="space-y-0.5 text-sm">
                    {drawings.slice(0, 8).map((item) => (
                      <li key={item.id} className={cn('flex items-center gap-1.5', shownIds.has(item.id) ? 'text-gray-200' : 'text-gray-500')}>
                        {shownIds.has(item.id) ? <Eye className="h-3.5 w-3.5 shrink-0" /> : <EyeOff className="h-3.5 w-3.5 shrink-0" />}
                        <span className="truncate">{item.name || 'Без названия'}</span>
                        <span className="ml-auto shrink-0 text-[10px] text-gray-500">{shapes(item.scene?.elements?.length ?? 0)}</span>
                      </li>
                    ))}
                    {drawings.length > 8 ? <li className="text-xs text-gray-500">и ещё {drawings.length - 8}</li> : null}
                  </ul>
                ) : null}
              </div>
            </LocationCard>
          </HoverCardContent>
        ) : null}
      </HoverCard>
      {children}
    </div>
  );
}
