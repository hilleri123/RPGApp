'use client';

import { useCallback, useEffect, useState } from 'react';
import { ApiError } from '@/app/services/api/base';
import { preparedSeedsApi, type PreparedSeed } from '@/app/services/api/preparedSeeds';

const listeners = new Set<() => void>();
// Последний известный запас по сессии: окно хода открывается уже с ним и сразу берёт жест,
// не дожидаясь своей загрузки списка.
const known = new Map<string, PreparedSeed[]>();
// Игры, где человек не игрок (мастер): запаса у него нет, и спрашивать на каждый ход незачем.
const notPlaying = new Set<string>();

export function notifyPreparedSeedsChanged() {
  listeners.forEach((listener) => listener());
}

export function usePreparedSeeds(sessionId: string | undefined) {
  const [items, setItemsState] = useState<PreparedSeed[]>(() => (sessionId ? known.get(sessionId) ?? [] : []));
  const setItems = useCallback(
    (next: PreparedSeed[] | ((prev: PreparedSeed[]) => PreparedSeed[])) => {
      setItemsState((prev) => {
        const value = typeof next === 'function' ? next(prev) : next;
        if (sessionId) known.set(sessionId, value);
        return value;
      });
    },
    [sessionId],
  );

  const reload = useCallback(async () => {
    if (!sessionId) {
      setItems([]);
      return;
    }
    if (notPlaying.has(sessionId)) return;
    try {
      const rows = await preparedSeedsApi.list(sessionId);
      setItems(Array.isArray(rows) ? rows : []);
    } catch (e) {
      // Обрыв сети запаса не отнимает: остаётся последний известный.
      if (!(e instanceof ApiError) || e.status !== 404) return;
      notPlaying.add(sessionId);
      setItems([]);
    }
  }, [sessionId, setItems]);

  useEffect(() => {
    void reload();
  }, [reload]);

  useEffect(() => {
    const onChange = () => {
      void reload();
    };
    listeners.add(onChange);
    return () => {
      listeners.delete(onChange);
    };
  }, [reload]);

  const add = useCallback(
    async (image: string) => {
      if (!sessionId) return;
      const row = await preparedSeedsApi.add(sessionId, image);
      setItems((prev) => [...prev, row].sort((a, b) => a.position - b.position));
      notifyPreparedSeedsChanged();
    },
    [sessionId, setItems],
  );

  const remove = useCallback(
    async (seedId: string) => {
      if (!sessionId) return;
      await preparedSeedsApi.remove(sessionId, seedId);
      setItems((prev) => prev.filter((item) => item.id !== seedId));
      notifyPreparedSeedsChanged();
    },
    [sessionId, setItems],
  );

  const reorder = useCallback(
    async (ids: string[]) => {
      if (!sessionId) return;
      const previous = items;
      const byId = new Map(items.map((item) => [item.id, item]));
      setItems(ids.map((id, position) => ({ ...byId.get(id)!, position })).filter((item) => item.id));
      try {
        const rows = await preparedSeedsApi.reorder(sessionId, ids);
        setItems(rows);
        notifyPreparedSeedsChanged();
      } catch {
        setItems(previous);
      }
    },
    [sessionId, items, setItems],
  );

  return { items, count: items.length, reload, add, remove, reorder };
}
