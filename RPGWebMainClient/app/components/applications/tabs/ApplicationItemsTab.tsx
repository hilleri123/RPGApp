// app/components/applications/tabs/ApplicationItemsTab.tsx
'use client';

import { Textarea } from '@/components/ui/textarea';
import { Package } from 'lucide-react';
import type { GrantedItem } from '@/app/services/types2';
import { GrantedItemsList } from '../GrantedItemsPanel';

interface Props {
  wish: string;
  granted: GrantedItem[];
  readOnly?: boolean;
  onChange: (v: string) => void;
}

/** Игрок пишет, какие предметы хочет. Выдаёт их только мастер. */
export function ApplicationItemsTab({ wish, granted, readOnly = false, onChange }: Props) {
  return (
    <div className="space-y-4">
      <div className="space-y-2">
        <div className="flex items-center gap-2 text-sm text-gray-400">
          <Package className="h-4 w-4" />
          <span>Какие предметы хочет персонаж</span>
        </div>
        <Textarea
          placeholder="Например: фамильный меч, верёвка, что-нибудь против нежити…"
          value={wish}
          disabled={readOnly}
          className="min-h-[140px] resize-none border-gray-700 bg-gray-900 text-white disabled:opacity-50"
          onChange={(e) => onChange(e.target.value)}
        />
        <p className="text-xs text-gray-600">
          Пишите свободно. Мастер подберёт предметы и сам выдаст их персонажу.
        </p>
      </div>
      <div className="space-y-2">
        <div className="text-sm text-gray-400">Уже выдано мастером</div>
        <GrantedItemsList granted={granted} />
      </div>
    </div>
  );
}
