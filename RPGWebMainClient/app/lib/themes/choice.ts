// Личный выбор темы: человек в лобби или за столом может взять другую тему, это видит только он.
// Хранится в браузере по сценарию и по сессии: лобби знает сценарий, стол — ещё и свою сессию.

const KEY = 'table-theme:';

export type ThemeScope = (string | null | undefined)[];

export const lobbyThemeScope = (lobbyId: string, scenarioId?: string | null): ThemeScope => [lobbyId, scenarioId];

function store(): Storage | null {
  try {
    return typeof window === 'undefined' ? null : window.localStorage;
  } catch {
    return null; // куки и хранилище запрещены
  }
}

/** Выбор по первому известному ключу. null — «как у сценария». */
export function readChoice(scope: ThemeScope): string | null {
  const s = store();
  for (const id of scope) {
    const value = id ? s?.getItem(KEY + id) : null;
    if (value) return value;
  }
  return null;
}

/** Игра началась: выбор из лобби переходит на её стол. */
export function carryChoice(from: ThemeScope, sessionId: string): void {
  writeChoice([sessionId], readChoice(from));
}

export function writeChoice(scope: ThemeScope, theme: string | null): void {
  const s = store();
  for (const id of scope) {
    if (!id || !s) continue;
    try {
      if (theme) s.setItem(KEY + id, theme);
      else s.removeItem(KEY + id);
    } catch {
      /* места нет: выбор проживёт до перезагрузки */
    }
  }
}
