'use client';

import { useMemo, useState } from 'react';
import type { Location } from '@/app/services/types2';
import type { GameSessionBase, MapOverlay, Scene } from '@/app/services/types/session';
import SceneMiniMap from './SceneMiniMap';
import {
  SceneCanvasView,
  assignedCanvas,
  canvasMapLocation,
  canvasesShownToPlayers,
  type TokenLook,
} from '@/app/components/session/masterView/scene/SceneCanvasView';
import { cn } from '@/lib/utils';

/**
 * Карта стола в карточке сцены. Игрок видит свой холст; мастер — ровно то же,
 * что игроки, а если им показаны разные холсты, переключается между ними.
 */
export function TableMapPreview({
  scene,
  scenes,
  session,
  locations,
  overlays,
  looks,
  userId,
  master = false,
}: {
  scene: Scene;
  scenes?: Scene[];
  session?: GameSessionBase | null;
  locations: Location[];
  overlays: MapOverlay[];
  looks: Record<string, TokenLook>;
  userId?: string | null;
  master?: boolean;
}) {
  const shown = useMemo(
    () => (master ? canvasesShownToPlayers(scene, (session?.players ?? []) as any[]) : []),
    [master, scene, session?.players],
  );
  const [picked, setPicked] = useState<string | null>(null);
  const canvas = master
    ? (shown.find((row) => row.canvas.id === picked) ?? shown[0])?.canvas ?? null
    : assignedCanvas(scene, userId);
  const map = canvasMapLocation(canvas, locations);

  if (!canvas || !map) {
    return (
      <SceneMiniMap
        scene={scene}
        location={scene.location ?? null}
        locations={locations.length ? locations : (scene.location ? [scene.location] : [])}
        scenes={scenes}
        session={session}
        dimHidden={master}
      />
    );
  }

  return (
    <div className="shrink-0 w-56">
      {shown.length > 1 ? (
        <div className="mb-1 flex flex-wrap gap-1" title="Игрокам показаны разные холсты">
          {shown.map((row) => (
            <button
              key={row.canvas.id}
              type="button"
              title={row.who.length ? `Видят: ${row.who.join(', ')}` : 'Холст стола'}
              onClick={() => setPicked(row.canvas.id)}
              className={cn(
                'max-w-full truncate rounded px-1.5 py-0.5 text-[10px]',
                row.canvas.id === canvas.id ? 'bg-sky-700 text-white' : 'bg-gray-800 text-white/70 hover:text-white',
              )}
            >
              {row.canvas.name || 'Холст'}
              {row.who.length ? ` · ${row.who.length}` : ''}
            </button>
          ))}
        </div>
      ) : (
        <div className="mb-1 truncate text-[10px] text-white/60">{canvas.name || 'Холст'}</div>
      )}
      <div className="h-40 overflow-hidden rounded-md border border-gray-700 bg-gray-900">
        <SceneCanvasView location={map} canvas={canvas} overlays={overlays} looks={looks} />
      </div>
    </div>
  );
}
