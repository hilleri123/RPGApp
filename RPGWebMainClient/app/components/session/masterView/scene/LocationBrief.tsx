'use client';

import { useState } from 'react';
import { Button } from '@/components/ui/button';
import { Dialog, DialogContent, DialogHeader, DialogTitle } from '@/components/ui/dialog';
import type { Location } from '@/app/services/types2';
import { plainText } from '@/lib/plainText';

/** Описание локации сцены под рукой у мастера: начало сразу, целиком — по кнопке. */
export function LocationBrief({ location }: { location: Location | null | undefined }) {
  const [open, setOpen] = useState(false);
  if (!location) return null;
  const short = plainText(location.description_for_master) || plainText(location.description_for_players);
  return (
    <div className="mt-3 border-t border-gray-800 pt-2">
      <div className="flex items-center gap-2">
        <div className="text-[11px] uppercase tracking-wide text-gray-500">Локация: {location.name}</div>
        <Button size="sm" variant="ghost" className="ml-auto h-6 px-2 text-xs" onClick={() => setOpen(true)}>
          Подробнее
        </Button>
      </div>
      {short ? (
        <p className="line-clamp-3 text-sm text-gray-300">{short}</p>
      ) : (
        <p className="text-xs text-gray-500">Описания нет.</p>
      )}
      <Dialog open={open} onOpenChange={setOpen}>
        <DialogContent className="bg-gray-900">
          <DialogHeader>
            <DialogTitle>{location.name}</DialogTitle>
          </DialogHeader>
          <div className="space-y-4 text-sm">
            <div>
              <div className="mb-1 text-xs text-gray-400">Мастеру</div>
              <div className="prose prose-invert max-w-none" dangerouslySetInnerHTML={{ __html: location.description_for_master || '—' }} />
            </div>
            <div>
              <div className="mb-1 text-xs text-gray-400">Игрокам</div>
              <div className="prose prose-invert max-w-none" dangerouslySetInnerHTML={{ __html: location.description_for_players || '—' }} />
            </div>
          </div>
        </DialogContent>
      </Dialog>
    </div>
  );
}
