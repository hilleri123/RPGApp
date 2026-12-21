'use client';

import React, { useState } from 'react';
import { Search } from 'lucide-react';
import { EntityComboBox } from '../EntityComboBox';
import { AdvancedEntitySearchDialog } from '../AdvancedEntitySearchDialog';
import type { IdName } from './SceneExposuresContext';

export type EntityCardRenderProps<T = IdName> = {
  item: T;
  readOnly: boolean;
  onRemove?: (id: string) => void;
  onEdit?: (id: string) => void;
};

export function EntityPickerList<T = IdName>(props: {
  title: string;
  readOnly?: boolean;

  searchOptions?: IdName[] | null;
  addPlaceholder?: string;

  selected: T[];

  onPick?: (id: string | null) => void;
  /** Есть — рядом с поиском появляется «Расширенный поиск» с выбором нескольких. */
  onPickMany?: (ids: string[]) => void;
  onRemove?: (id: string) => void;
  onEdit?: (id: string) => void;

  renderCard: (p: EntityCardRenderProps<T>) => React.ReactNode;

  emptyText?: string;

  getKey?: (item: T, idx: number) => React.Key;
  comboFilterItem?: (item: IdName, query: string) => boolean;
  comboHeader?: React.ReactNode;
}) {
  const {
    title,
    readOnly,
    searchOptions,
    addPlaceholder,
    selected,
    onPick,
    onPickMany,
    onRemove,
    onEdit,
    renderCard,
    emptyText,
    getKey,
    comboFilterItem,
    comboHeader,
  } = props;

  const ro = !!readOnly;
  const showPicker = !!searchOptions && !!onPick;
  const [advanced, setAdvanced] = useState(false);
  const taken = new Set((selected ?? []).map((x: any) => `one:${String(x?.id)}`));

  return (
    <div className="space-y-3">
      {showPicker && (
        <div className="space-y-2">
          {comboHeader}
          <div className="flex items-start gap-2">
            <div className="min-w-0 flex-1">
              <EntityComboBox
                value={null}
                items={searchOptions!}
                placeholder={addPlaceholder ?? 'Добавить...'}
                readOnly={ro}
                onChange={onPick}
                filterItem={comboFilterItem}
              />
            </div>
            {onPickMany && !ro ? (
              <button
                type="button"
                title="Расширенный поиск: теги, название, несколько сразу"
                onClick={() => setAdvanced(true)}
                className="flex h-9 shrink-0 items-center gap-1 rounded-md border border-zinc-700 px-2 text-xs text-gray-300 hover:border-zinc-500"
              >
                <Search className="h-3.5 w-3.5" /> Расширенный
              </button>
            ) : null}
          </div>
        </div>
      )}
      {onPickMany && searchOptions ? (
        <AdvancedEntitySearchDialog
          open={advanced}
          onClose={() => setAdvanced(false)}
          title={`${title}: расширенный поиск`}
          typeLabels={{ one: title }}
          entries={searchOptions.map((o) => ({ type: 'one', id: String(o.id), name: o.name, tags: (o as any).tags ?? [] }))}
          exclude={taken}
          onAdd={(picked) => onPickMany(picked.map((p) => p.id))}
        />
      ) : null}

      <div className="space-y-2">
        <div className="text-xs text-gray-400">{title}</div>

        {(selected ?? []).length === 0 ? (
          <div className="text-sm text-gray-400">{emptyText ?? 'Пусто.'}</div>
        ) : (
          <div className="space-y-2">
            {(selected ?? []).map((x, idx) => (
              <React.Fragment key={getKey ? getKey(x, idx) : idx}>
                {renderCard({ item: x, readOnly: ro, onRemove, onEdit })}
              </React.Fragment>
            ))}
          </div>
        )}
      </div>
    </div>
  );
}