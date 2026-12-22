'use client';

import { useState } from 'react';
import { Plus } from 'lucide-react';
import { Button } from '@/components/ui/button';
import { Dialog, DialogContent, DialogFooter, DialogHeader, DialogTitle } from '@/components/ui/dialog';
import type { Location } from '@/app/services/types2';
import type { Scene, SceneCanvasBoard } from '@/app/services/types/session';
import { locationHasMap } from './CanvasDialogs';
import { LocationTreeView, RowButton, TreeHeader } from './LocationTreeTab';
import type { TokenLook } from './SceneCanvasView';

/** Новый холст: то же дерево, что во вкладке «Локация», на строке — «Создать холст». */
export function CreateCanvasDialog({
  open,
  onClose,
  locations,
  rootId,
  scene,
  scenes,
  looks,
  canvases,
  onCreate,
  onCreateAll,
}: {
  open: boolean;
  onClose: () => void;
  locations: Location[];
  rootId: string | null;
  scene: Scene;
  scenes: Scene[];
  looks: Record<string, TokenLook>;
  canvases: SceneCanvasBoard[];
  onCreate: (locationId: string) => void;
  onCreateAll?: () => void;
}) {
  const [showWho, setShowWho] = useState(true);
  const [wholeTree, setWholeTree] = useState(false);
  const byLocation = new Map<string, SceneCanvasBoard[]>();
  for (const canvas of canvases) {
    const key = String(canvas.location_id);
    byLocation.set(key, [...(byLocation.get(key) ?? []), canvas]);
  }
  return (
    <Dialog open={open} onOpenChange={(next) => { if (!next) onClose(); }}>
      <DialogContent className="bg-gray-900">
        <DialogHeader>
          <DialogTitle>Новый холст</DialogTitle>
        </DialogHeader>
        <div className="space-y-2 text-gray-200">
          <div className="text-xs text-gray-400">
            Холст строится по карте локации. Без карты холст не создаётся — такие локации бледные.
          </div>
          <TreeHeader showWho={showWho} setShowWho={setShowWho}>
            <label className="flex items-center gap-1.5">
              <input type="checkbox" checked={wholeTree} onChange={(event) => setWholeTree(event.target.checked)} />
              Все локации сценария
            </label>
          </TreeHeader>
          <div className="max-h-[60vh] max-w-2xl overflow-auto">
            <LocationTreeView
              locations={locations}
              rootId={wholeTree ? null : rootId}
              currentId={String(scene.location?.id ?? '')}
              scenes={scenes}
              looks={looks}
              showWho={showWho}
              dimmed={(loc) => !locationHasMap(loc)}
              note={(loc) => {
                const own = byLocation.get(String(loc.id)) ?? [];
                return own.length ? (
                  <span className="ml-2 text-[10px] text-sky-300">
                    холст: {own.map((canvas) => canvas.name || 'Холст').join(', ')}
                    {own.some((canvas) => canvas.id === scene.shown_canvas_id) ? ' · у стола' : ''}
                  </span>
                ) : null;
              }}
              action={(loc) => (locationHasMap(loc) ? (
                <RowButton title={`Холст по карте «${loc.name}»`} onClick={() => { onCreate(String(loc.id)); onClose(); }}>
                  <Plus className="h-3 w-3" /> Создать холст
                </RowButton>
              ) : null)}
            />
          </div>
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
