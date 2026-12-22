'use client';

import { useMemo } from "react";
import { usePlayerSessionWebSocket } from "@/app/services/hooks/usePlayerSessionWebSocket";
import { SceneCanvasView, assignedCanvas, canvasMapLocation, useTokenLooks } from "../masterView/scene/SceneCanvasView";

interface PlayerMapTabProps {
  sessionId: string;
  compact?: boolean;
}

export default function PlayerMapTab({ sessionId }: PlayerMapTabProps) {
  const { scene, session, locations, mapOverlays, selfPlayer, characters, npcs, items } = usePlayerSessionWebSocket(sessionId);

  const canvas = useMemo(
    () => assignedCanvas(scene, selfPlayer?.user?.id),
    [scene, selfPlayer?.user?.id],
  );

  const location = canvasMapLocation(canvas, locations);

  const looks = useTokenLooks({
    characters: [...(scene?.characters ?? []), ...(characters ?? [])],
    npcs,
    items,
    players: session?.players ?? [],
  });

  if (!scene || !canvas || !location) {
    return (
      <div className="text-xs text-gray-400 p-2">
        Карта недоступна — персонаж не на сцене.
      </div>
    );
  }

  return (
    <div className="h-full min-h-0">
      <SceneCanvasView
        location={location}
        canvas={canvas}
        overlays={mapOverlays ?? []}
        looks={looks}
      />
    </div>
  );
}
