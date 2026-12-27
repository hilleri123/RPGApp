'use client';

import { useMemo, useState } from 'react';
import { Info, Package, Plus, Trash2, Users } from 'lucide-react';
import { Button } from '@/components/ui/button';
import { Input } from '@/components/ui/input';
import { useSessionWebSocket } from '@/app/services/hooks/useSessionWebSocket';
import type { ContainerItem, ItemContainer } from '@/app/services/types2';

function itemIdOf(it: ContainerItem): string {
  return String(it.item_id ?? it.id);
}

function ownerLabel(c: ItemContainer, names: Record<string, string>): string {
  if (!c.owner_id) return c.open_to_players ? 'общий · всем игрокам' : 'общий · только мастер';
  return names[String(c.owner_id)] ?? (c.owner_type === 'npc' ? 'НПС' : 'персонаж');
}

/**
 * Контейнеры в сессии. Игроку — контейнеры его персонажа и общие открытые (их отбирает
 * зона видимости), мастеру — все. Перекладывание целиком или частью стопки.
 */
export function SessionContainersPanel({
  sessionId,
  characterId,
  onItemInfo,
  onDrop,
  canDrop = false,
}: {
  sessionId: string;
  /** Игрок: id его персонажа, чтобы отличать свои контейнеры от общих. */
  characterId?: string | null;
  onItemInfo?: (item: ContainerItem) => void;
  /** Бросить предмет в сцену (только из своих контейнеров). */
  onDrop?: (itemId: string) => void;
  canDrop?: boolean;
}) {
  const {
    containers, characters, npcs, isMaster,
    createContainer, updateContainer, deleteContainer, moveToContainer,
  } = useSessionWebSocket(sessionId) as any;
  const [moveTo, setMoveTo] = useState<Record<string, string>>({});
  const [moveQty, setMoveQty] = useState<Record<string, string>>({});
  const [newName, setNewName] = useState('');

  const names = useMemo(() => {
    const m: Record<string, string> = {};
    for (const x of [...(characters ?? []), ...(npcs ?? [])]) if (x?.id) m[String(x.id)] = x.name;
    return m;
  }, [characters, npcs]);

  const list: ItemContainer[] = useMemo(() => {
    const rows: ItemContainer[] = Array.isArray(containers) ? containers : [];
    const visible = isMaster
      ? rows
      : rows.filter((c) =>
          (c.owner_type === 'character' && String(c.owner_id) === String(characterId)) ||
          (!c.owner_id && c.open_to_players),
        );
    const rank = (c: ItemContainer) =>
      String(c.owner_id) === String(characterId) ? 0 : !c.owner_id ? 1 : 2;
    return [...visible].sort(
      (a, b) => rank(a) - rank(b) || Number(b.is_default) - Number(a.is_default) || a.name.localeCompare(b.name),
    );
  }, [containers, isMaster, characterId]);

  const own = (c: ItemContainer) => c.owner_type === 'character' && String(c.owner_id) === String(characterId);

  return (
    <div className="space-y-2">
      {isMaster && (
        <div className="flex items-center gap-1">
          <Input
            value={newName}
            onChange={(e) => setNewName(e.target.value)}
            placeholder="Общий контейнер"
            className="h-8 text-xs flex-1"
          />
          <Button
            type="button"
            size="sm"
            variant="outline"
            className="h-8 gap-1"
            onClick={() => {
              createContainer({ name: newName || 'Общий сундук', open_to_players: true });
              setNewName('');
            }}
            title="Новый общий контейнер, открытый всем игрокам"
          >
            <Plus className="w-3.5 h-3.5" /> Общий
          </Button>
        </div>
      )}

      {list.length === 0 && <div className="text-xs text-gray-500 italic">Контейнеров нет.</div>}

      {list.map((c) => {
        const targets = list.filter((x) => x.id !== c.id && (isMaster || own(x) || (!x.owner_id && x.open_to_players)));
        return (
          <div
            key={c.id}
            className={`theme-zone ${own(c) || c.open_to_players ? 'theme-open' : 'theme-hidden'} rounded border border-gray-700 bg-gray-900/40 p-2 space-y-1.5`}
          >
            <div className="flex items-center gap-2">
              <Package className="w-4 h-4 text-gray-400 shrink-0" />
              <span className="text-sm text-gray-100 truncate">{c.name}</span>
              {c.is_default && <span className="text-[10px] uppercase text-emerald-400">основной</span>}
              <span className="text-[11px] text-gray-500 truncate">{ownerLabel(c, names)}</span>
              <span className="flex-1" />
              {isMaster && !c.owner_id && (
                <label className="flex items-center gap-1 text-[11px] text-gray-300" title="Доступ всем игрокам">
                  <input
                    type="checkbox"
                    checked={c.open_to_players}
                    onChange={(e) => updateContainer(c.id, { open_to_players: e.target.checked })}
                  />
                  <Users className="w-3.5 h-3.5" />
                </label>
              )}
              {isMaster && !c.is_default && (
                <button
                  type="button"
                  className="text-gray-500 hover:text-red-400"
                  title="Удалить контейнер"
                  onClick={() => deleteContainer(c.id)}
                >
                  <Trash2 className="w-3.5 h-3.5" />
                </button>
              )}
            </div>

            {(c.items ?? []).length === 0 ? (
              <div className="text-xs text-gray-500">Пусто</div>
            ) : (
              <ul className="space-y-1">
                {c.items.map((it) => {
                  const id = itemIdOf(it);
                  const key = `${c.id}:${id}`;
                  return (
                    <li key={key} className="flex items-center gap-1.5 text-sm">
                      <span className="flex-1 truncate text-gray-200">
                        {it.name}
                        {it.qty > 1 && <span className="text-gray-400"> ×{it.qty}</span>}
                      </span>
                      {onItemInfo && (
                        <button type="button" className="text-gray-500 hover:text-gray-200" onClick={() => onItemInfo(it)} title="Подробнее">
                          <Info className="w-3.5 h-3.5" />
                        </button>
                      )}
                      {onDrop && own(c) && (
                        <Button
                          type="button"
                          size="sm"
                          variant="ghost"
                          className="h-7 px-2 text-xs"
                          disabled={!canDrop}
                          title={canDrop ? 'Бросить в сцену' : 'Бросить можно только в сцене'}
                          onClick={() => onDrop(id)}
                        >
                          Бросить
                        </Button>
                      )}
                      {targets.length > 0 && (
                        <>
                          {it.qty > 1 && (
                            <Input
                              type="number"
                              min={1}
                              max={it.qty}
                              value={moveQty[key] ?? String(it.qty)}
                              onChange={(e) => setMoveQty((p) => ({ ...p, [key]: e.target.value }))}
                              className="h-7 w-14 text-xs"
                              title="Сколько переложить"
                            />
                          )}
                          <select
                            className="h-7 bg-gray-900 border border-gray-700 rounded px-1 text-xs max-w-[9rem]"
                            value={moveTo[key] ?? ''}
                            onChange={(e) => setMoveTo((p) => ({ ...p, [key]: e.target.value }))}
                          >
                            <option value="">куда…</option>
                            {targets.map((t) => (
                              <option key={t.id} value={t.id}>
                                {t.name}{t.owner_id && !own(t) ? ` (${names[String(t.owner_id)] ?? ''})` : ''}
                              </option>
                            ))}
                          </select>
                          <Button
                            type="button"
                            size="sm"
                            variant="outline"
                            className="h-7 text-xs"
                            disabled={!moveTo[key]}
                            onClick={() => moveToContainer(id, moveTo[key], Number(moveQty[key] ?? it.qty) || it.qty)}
                          >
                            →
                          </Button>
                        </>
                      )}
                    </li>
                  );
                })}
              </ul>
            )}
          </div>
        );
      })}
    </div>
  );
}
