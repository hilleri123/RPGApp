'use client';

import { useEffect, useState } from 'react';

/** Дольше тему не ждём: экран важнее оформления. */
const WAIT_MS = 3000;

/**
 * Тема сценария с сервера. undefined — ещё едет: экран лучше показать сразу в теме, чем перекрасить
 * его на глазах. Не доехала — экран обычный.
 */
export function useStoredTheme(id: string, load: (id: string) => Promise<{ theme: string | null }>): string | null | undefined {
  const [state, setState] = useState<{ id: string; theme: string | null } | null>(null);
  useEffect(() => {
    let stale = false;
    const done = (theme: string | null) => {
      if (!stale) setState({ id, theme });
    };
    const timer = setTimeout(() => done(null), WAIT_MS);
    load(id).then((r) => done(r.theme ?? null), () => done(null)).finally(() => clearTimeout(timer));
    return () => {
      stale = true;
      clearTimeout(timer);
    };
  }, [id, load]);
  return state?.id === id ? state.theme : undefined;
}
