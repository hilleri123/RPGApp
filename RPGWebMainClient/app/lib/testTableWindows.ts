import { TEST_PLAYER_PARAM } from '@/app/services/testPlayer';
import type { TestTable } from '@/app/services/api/scenario';

/** Окно пробной игры: чьё оно, адрес и место на экране. */
export interface TestWindow {
  key: string;
  url: string;
  left: number;
  top: number;
  width: number;
  height: number;
}

type Screen = { left: number; top: number; width: number; height: number };

const MIN_HEIGHT = 480;

/** Мастер слева, игроки столбиком справа; кому не хватает высоты — ложатся внахлёст. */
export function testTableWindows(table: TestTable, screen: Screen): TestWindow[] {
  const masterWidth = Math.round(screen.width * 0.6);
  const n = table.players.length;
  const height = Math.max(Math.floor(screen.height / Math.max(n, 1)), Math.min(MIN_HEIGHT, screen.height));
  const step = n > 1 ? Math.floor((screen.height - height) / (n - 1)) : 0;
  const base = `/session/${table.session_id}`;
  return [
    { key: 'master', url: base, left: screen.left, top: screen.top, width: masterWidth, height: screen.height },
    ...table.players.map((p, i) => ({
      key: p.user_id,
      url: `${base}?${TEST_PLAYER_PARAM}=${p.user_id}`,
      left: screen.left + masterWidth,
      top: screen.top + i * step,
      width: screen.width - masterWidth,
      height,
    })),
  ];
}

/** Открывает окно или показывает уже открытое. null — браузер не дал. */
export function openTestWindow(sessionId: string, w: TestWindow): Window | null {
  return window.open(
    w.url,
    `rpg-test-${sessionId}-${w.key}`,
    `popup=yes,left=${w.left},top=${w.top},width=${w.width},height=${w.height},resizable=yes,scrollbars=yes`,
  );
}

export function currentScreen(): Screen {
  const s = window.screen as globalThis.Screen & { availLeft?: number; availTop?: number };
  return { left: s.availLeft ?? 0, top: s.availTop ?? 0, width: s.availWidth, height: s.availHeight };
}
