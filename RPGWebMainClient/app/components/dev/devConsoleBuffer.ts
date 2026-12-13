/**
 * Буфер последних ошибок для комментариев с дев-стенда: console.error/warn,
 * необработанные ошибки и отказы промисов, ответы fetch со статусом >= 400.
 * Ставится один раз; хранит последние 50 записей за 10 минут.
 */

export type DevErrorEntry = { at: string; kind: string; message: string };

const LIMIT = 50;
const WINDOW_MS = 10 * 60 * 1000;
const buffer: { ts: number; entry: DevErrorEntry }[] = [];
let installed = false;

function stringify(arg: unknown): string {
  if (arg instanceof Error) return `${arg.name}: ${arg.message}${arg.stack ? `\n${arg.stack.split('\n').slice(1, 4).join('\n')}` : ''}`;
  if (typeof arg === 'string') return arg;
  try {
    return JSON.stringify(arg);
  } catch {
    return String(arg);
  }
}

function push(kind: string, message: string) {
  const ts = Date.now();
  buffer.push({ ts, entry: { at: new Date(ts).toISOString(), kind, message: message.slice(0, 2000) } });
  while (buffer.length > LIMIT) buffer.shift();
}

export function recentDevErrors(): DevErrorEntry[] {
  const since = Date.now() - WINDOW_MS;
  return buffer.filter((x) => x.ts >= since).map((x) => x.entry);
}

export function installDevConsoleBuffer() {
  if (installed || typeof window === 'undefined') return;
  installed = true;

  for (const level of ['error', 'warn'] as const) {
    const original = console[level].bind(console);
    console[level] = (...args: unknown[]) => {
      push(`console.${level}`, args.map(stringify).join(' '));
      original(...args);
    };
  }

  window.addEventListener('error', (e) => {
    push('window.error', e.error ? stringify(e.error) : `${e.message} (${e.filename}:${e.lineno})`);
  });
  window.addEventListener('unhandledrejection', (e) => {
    push('unhandledrejection', stringify((e as PromiseRejectionEvent).reason));
  });

  const originalFetch = window.fetch.bind(window);
  window.fetch = async (input: RequestInfo | URL, init?: RequestInit) => {
    const method = (init?.method || (input instanceof Request ? input.method : 'GET')).toUpperCase();
    const url = typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
    try {
      const res = await originalFetch(input as any, init);
      if (res.status >= 400 && !url.includes('/dev/feedback')) {
        push('fetch', `${method} ${url} → ${res.status}`);
      }
      return res;
    } catch (err) {
      push('fetch', `${method} ${url} → ${stringify(err)}`);
      throw err;
    }
  };
}
