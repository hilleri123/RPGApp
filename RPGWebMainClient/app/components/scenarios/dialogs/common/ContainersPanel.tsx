'use client';

import { useCallback, useEffect, useMemo, useState } from 'react';
import { Package, Plus, Trash2, Users } from 'lucide-react';
import { Button } from '@/components/ui/button';
import { Input } from '@/components/ui/input';
import { ContainersApiService } from '@/app/services/api/containers';
import type { EntityData, ItemContainer } from '@/app/services/types2';
import { useScenarioOptional } from '../../ScenarioContext';

type Owner = { type: 'character' | 'npc'; id: string } | { type: 'shared' };

/** data контейнера без своего редактора у правил: простые пары «ключ — значение». */
function GenericContainerData({
  data,
  readOnly,
  onSave,
}: {
  data: EntityData;
  readOnly: boolean;
  onSave: (next: EntityData) => void;
}) {
  const visible = Object.entries(data || {}).filter(([k]) => k !== 'rule_id_str' && k !== 'derived');
  const [key, setKey] = useState('');
  const [value, setValue] = useState('');
  if (readOnly && visible.length === 0) return null;
  return (
    <div className="space-y-1 text-xs">
      {visible.map(([k, v]) => (
        <div key={k} className="flex items-center gap-2">
          <span className="text-gray-400 min-w-[6rem]">{k}</span>
          <span className="text-gray-200 flex-1 truncate">{typeof v === 'object' ? JSON.stringify(v) : String(v)}</span>
          {!readOnly && (
            <button
              type="button"
              className="text-gray-500 hover:text-red-400"
              onClick={() => {
                const next = { ...(data || {}) };
                delete (next as any)[k];
                onSave(next);
              }}
              title="Убрать поле"
            >
              ×
            </button>
          )}
        </div>
      ))}
      {!readOnly && (
        <div className="flex items-center gap-1">
          <Input value={key} onChange={(e) => setKey(e.target.value)} placeholder="поле" className="h-7 text-xs w-28" />
          <Input value={value} onChange={(e) => setValue(e.target.value)} placeholder="значение" className="h-7 text-xs flex-1" />
          <Button
            type="button"
            size="sm"
            variant="outline"
            className="h-7"
            disabled={!key.trim()}
            onClick={() => {
              const num = Number(value);
              onSave({ ...(data || {}), [key.trim()]: value.trim() !== '' && !Number.isNaN(num) ? num : value });
              setKey('');
              setValue('');
            }}
          >
            +
          </Button>
        </div>
      )}
    </div>
  );
}

/**
 * Контейнеры владельца (или общие контейнеры сценария): стопки предметов с количеством,
 * перекладывание (целиком или частью стопки), создание, переименование и удаление.
 * Изменения пишутся сразу, без сохранения формы.
 */
export function ContainersPanel({
  scenarioId,
  owner,
  readOnly = false,
  reloadKey,
  onChanged,
}: {
  scenarioId: string;
  owner: Owner;
  readOnly?: boolean;
  /** Сменить, чтобы перечитать (например, после сохранения формы владельца). */
  reloadKey?: unknown;
  onChanged?: () => void;
}) {
  const api = useMemo(() => new ContainersApiService(scenarioId), [scenarioId]);
  const rulesUI = (useScenarioOptional() as any)?.rulesUI;
  const RulesEditor = rulesUI?.ContainerDataEditor;
  const [containers, setContainers] = useState<ItemContainer[]>([]);
  const [error, setError] = useState<string | null>(null);
  const [newName, setNewName] = useState('');
  const [moveQty, setMoveQty] = useState<Record<string, string>>({});
  const [moveTo, setMoveTo] = useState<Record<string, string>>({});

  const load = useCallback(async () => {
    try {
      const rows = await api.list(
        owner.type === 'character'
          ? { characterId: owner.id }
          : owner.type === 'npc'
            ? { npcId: owner.id }
            : { shared: true },
      );
      setContainers(rows);
      setError(null);
    } catch (e: any) {
      setError(e?.message ?? 'Не удалось загрузить контейнеры');
    }
  }, [api, owner]);

  useEffect(() => {
    void load();
  }, [load, reloadKey]);

  const run = async (fn: () => Promise<unknown>) => {
    try {
      await fn();
      await load();
      onChanged?.();
    } catch (e: any) {
      setError(e?.message ?? 'Не получилось');
    }
  };

  const ownerPayload =
    owner.type === 'character' ? { character_id: owner.id } : owner.type === 'npc' ? { npc_id: owner.id } : {};

  return (
    <div className="space-y-2">
      <div className="flex items-center justify-between gap-2">
        <div className="text-sm font-medium text-gray-200 flex items-center gap-1.5">
          <Package className="w-4 h-4" /> {owner.type === 'shared' ? 'Общие контейнеры' : 'Контейнеры'}
        </div>
        {!readOnly && (
          <div className="flex items-center gap-1">
            <Input
              value={newName}
              onChange={(e) => setNewName(e.target.value)}
              placeholder="Новый контейнер"
              className="h-8 w-40 text-xs"
            />
            <Button
              type="button"
              size="sm"
              variant="outline"
              className="h-8 gap-1"
              onClick={() =>
                run(async () => {
                  await api.create({ name: newName || 'Контейнер', ...ownerPayload, open_to_players: false });
                  setNewName('');
                })
              }
            >
              <Plus className="w-3.5 h-3.5" /> Контейнер
            </Button>
          </div>
        )}
      </div>

      {error && <div className="text-xs text-red-400">{error}</div>}

      {containers.map((c) => (
        <div key={c.id} className="rounded border border-gray-700 bg-gray-900/40 p-2 space-y-2">
          <div className="flex items-center gap-2">
            {readOnly ? (
              <span className="text-sm text-gray-100">{c.name}</span>
            ) : (
              <Input
                defaultValue={c.name}
                className="h-7 text-sm flex-1"
                onBlur={(e) => {
                  const name = e.target.value.trim();
                  if (name && name !== c.name) void run(() => api.update(c.id, { name }));
                }}
              />
            )}
            {c.is_default && (
              <span className="text-[10px] uppercase text-emerald-400 border border-emerald-800 rounded px-1">основной</span>
            )}
            {owner.type === 'shared' && (
              <label className="flex items-center gap-1 text-xs text-gray-300">
                <input
                  type="checkbox"
                  checked={c.open_to_players}
                  disabled={readOnly}
                  onChange={(e) => void run(() => api.update(c.id, { open_to_players: e.target.checked }))}
                />
                <Users className="w-3.5 h-3.5" /> доступ всем игрокам
              </label>
            )}
            {!readOnly && !c.is_default && (
              <Button
                type="button"
                size="sm"
                variant="ghost"
                className="h-7 px-2 text-red-400"
                title={owner.type === 'shared' ? 'Удалить (предметы станут свободными)' : 'Удалить (предметы уйдут в основной)'}
                onClick={() => void run(() => api.remove(c.id))}
              >
                <Trash2 className="w-3.5 h-3.5" />
              </Button>
            )}
          </div>

          {c.items.length === 0 ? (
            <div className="text-xs text-gray-500">Пусто</div>
          ) : (
            <ul className="space-y-1">
              {c.items.map((it) => {
                const key = `${c.id}:${it.id}`;
                const others = containers.filter((x) => x.id !== c.id);
                return (
                  <li key={key} className="flex items-center gap-2 text-sm">
                    <span className="flex-1 truncate text-gray-200">
                      {it.name}
                      {it.qty > 1 && <span className="text-gray-400"> ×{it.qty}</span>}
                      {it.equipped && <span className="ml-1 text-[10px] text-amber-300">надето</span>}
                    </span>
                    {!readOnly && others.length > 0 && (
                      <>
                        {it.qty > 1 && (
                          <Input
                            type="number"
                            min={1}
                            max={it.qty}
                            value={moveQty[key] ?? String(it.qty)}
                            onChange={(e) => setMoveQty((p) => ({ ...p, [key]: e.target.value }))}
                            className="h-7 w-16 text-xs"
                            title="Сколько переложить"
                          />
                        )}
                        <select
                          className="h-7 bg-gray-900 border border-gray-700 rounded px-1 text-xs"
                          value={moveTo[key] ?? ''}
                          onChange={(e) => setMoveTo((p) => ({ ...p, [key]: e.target.value }))}
                        >
                          <option value="">куда…</option>
                          {others.map((o) => (
                            <option key={o.id} value={o.id}>{o.name}</option>
                          ))}
                        </select>
                        <Button
                          type="button"
                          size="sm"
                          variant="outline"
                          className="h-7"
                          disabled={!moveTo[key]}
                          onClick={() =>
                            void run(() =>
                              api.putItem(moveTo[key], String(it.id), Number(moveQty[key] ?? it.qty) || it.qty),
                            )
                          }
                        >
                          Переложить
                        </Button>
                      </>
                    )}
                  </li>
                );
              })}
            </ul>
          )}

          {RulesEditor ? (
            <RulesEditor
              data={c.data}
              readOnly={readOnly}
              container={c}
              onChange={(next: EntityData) => void run(() => api.update(c.id, { data: next }))}
            />
          ) : (
            <GenericContainerData
              data={c.data}
              readOnly={readOnly}
              onSave={(next) => void run(() => api.update(c.id, { data: next }))}
            />
          )}
        </div>
      ))}
    </div>
  );
}
