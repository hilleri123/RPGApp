import { useSessionsStore } from '@/app/services/stores/sessions';
import { recentDevErrors } from './devConsoleBuffer';

export const DEV_FEEDBACK_ENABLED = process.env.NEXT_PUBLIC_DEV_FEEDBACK === '1';

export type DevFeedbackDraft = {
  url: string;
  screenshot: string | null;
  meta: Record<string, any>;
};

declare global {
  interface Window {
    __devFeedbackDraft?: DevFeedbackDraft;
  }
}

/** Ключи, которые в снимок состояния не кладём: тяжёлые и для разбора не нужные. */
const HEAVY_KEYS = new Set(['excalidraw_map_json', 'logs', 'map_overlays', 'audio', 'timeline', 'fullSession']);
const MAX_META_BYTES = 2 * 1024 * 1024;

function trimmed(value: unknown, maxString: number): unknown {
  return JSON.parse(
    JSON.stringify(value ?? null, (key, v) => {
      if (HEAVY_KEYS.has(key)) return undefined;
      if (typeof v === 'string' && v.length > maxString) return `${v.slice(0, maxString)}…(${v.length})`;
      return v;
    }),
  );
}

function idsFromPath(pathname: string) {
  const pick = (re: RegExp) => pathname.match(re)?.[1] ?? null;
  return {
    session_id: pick(/\/session\/([0-9a-f-]{36})/i),
    lobby_id: pick(/\/lobby\/([0-9a-f-]{36})/i),
    scenario_id: pick(/\/scenarios?\/([0-9a-f-]{36})/i),
  };
}

/** Состояние приложения для комментария: где, кто, стор текущей сессии и ошибки. */
export function collectDevFeedbackMeta(user: { id?: string; full_name?: string | null } | null): Record<string, any> {
  const { pathname, search, href } = window.location;
  const ids = idsFromPath(pathname);
  const sessions = useSessionsStore.getState().sessions as Record<string, any>;
  const current = ids.session_id ? sessions[ids.session_id] : null;
  const role = current ? (current.isMaster ? 'master' : current.isPlayer ? 'player' : 'observer') : null;
  const context = {
    ...ids,
    role,
    path: pathname,
    query: search,
    href,
    viewport: `${window.innerWidth}x${window.innerHeight}@${window.devicePixelRatio}`,
    user_agent: navigator.userAgent,
    user: user ? { id: user.id, name: user.full_name } : null,
  };
  let state: unknown = current;
  for (const maxString of [4000, 800, 200]) {
    const meta = { context, errors: recentDevErrors(), session_state: trimmed(state, maxString) };
    if (new Blob([JSON.stringify(meta)]).size <= MAX_META_BYTES) return meta;
  }
  return { context, errors: recentDevErrors(), session_state: '(слишком большое, не сохранено)' };
}

export async function sendDevFeedback(draft: DevFeedbackDraft, title: string, text: string): Promise<string> {
  const form = new FormData();
  form.append('title', title);
  form.append('text', text);
  form.append('url', draft.url);
  form.append('meta', JSON.stringify(draft.meta));
  if (draft.screenshot) {
    const blob = await (await fetch(draft.screenshot)).blob();
    form.append('screenshot', blob, 'screenshot.png');
  }
  const res = await fetch(`${window.location.origin}/api/dev/feedback`, {
    method: 'POST',
    body: form,
    credentials: 'include',
  });
  if (!res.ok) throw new Error(`Сервер ответил ${res.status}: ${await res.text()}`);
  return (await res.json()).folder as string;
}
