'use client';

import { useEffect, useState } from 'react';
import { MessageSquarePlus, X } from 'lucide-react';
import { useAuth } from '@/app/services/hooks/useAuth';
import { installDevConsoleBuffer } from './devConsoleBuffer';
import { collectDevFeedbackMeta, DEV_FEEDBACK_ENABLED, type DevFeedbackDraft } from './devFeedbackDraft';
import { DevFeedbackForm } from './DevFeedbackForm';

const ROOT_ID = 'dev-feedback-root';

if (DEV_FEEDBACK_ENABLED) installDevConsoleBuffer();

async function captureViewport(): Promise<string | null> {
  try {
    const { domToPng } = await import('modern-screenshot');
    return await domToPng(document.documentElement, {
      width: window.innerWidth,
      height: window.innerHeight,
      scale: Math.min(window.devicePixelRatio || 1, 2),
      filter: (node) => !(node instanceof HTMLElement && node.id === ROOT_ID),
    });
  } catch (err) {
    console.warn('dev-feedback: снимок не получился', err);
    return null;
  }
}

/**
 * Кнопка «Оставить комментарий» поверх всего — только на дев-стенде
 * (NEXT_PUBLIC_DEV_FEEDBACK=1). Сначала снимок экрана и состояние, потом форма
 * во всплывающем окне: модальные диалоги держат фокус и не дали бы печатать.
 */
export function DevFeedbackButton() {
  const { user } = useAuth() as any;
  const [busy, setBusy] = useState(false);
  const [inline, setInline] = useState<DevFeedbackDraft | null>(null);
  const [saved, setSaved] = useState<string | null>(null);

  useEffect(() => {
    if (!saved) return;
    const t = setTimeout(() => setSaved(null), 4000);
    return () => clearTimeout(t);
  }, [saved]);

  if (!DEV_FEEDBACK_ENABLED) return null;

  const open = async () => {
    if (busy) return;
    setBusy(true);
    try {
      const screenshot = await captureViewport();
      const draft: DevFeedbackDraft = { url: window.location.href, screenshot, meta: collectDevFeedbackMeta(user ?? null) };
      window.__devFeedbackDraft = draft;
      const popup = window.open('/dev-feedback', 'dev-feedback', 'width=560,height=720');
      if (!popup) setInline(draft);
    } finally {
      setBusy(false);
    }
  };

  const stop = (e: React.SyntheticEvent) => e.stopPropagation();

  return (
    <div
      id={ROOT_ID}
      onPointerDown={stop}
      onMouseDown={stop}
      onClick={stop}
      style={{ position: 'fixed', right: 16, bottom: 16, zIndex: 2147483000, pointerEvents: 'auto' }}
    >
      {inline && (
        <div className="mb-2 w-[22rem] rounded-lg border border-gray-700 bg-gray-950 p-3 shadow-2xl">
          <div className="mb-2 flex items-center justify-between text-sm font-medium text-gray-100">
            Комментарий
            <button type="button" onClick={() => setInline(null)} className="text-gray-500 hover:text-gray-200">
              <X className="h-4 w-4" />
            </button>
          </div>
          <DevFeedbackForm draft={inline} onDone={(folder) => { setInline(null); setSaved(folder); }} />
        </div>
      )}
      {saved && (
        <div className="mb-2 max-w-[22rem] rounded bg-emerald-900/90 px-3 py-1.5 text-xs text-emerald-100">
          Сохранено: {saved}
        </div>
      )}
      <button
        type="button"
        onClick={() => void open()}
        disabled={busy}
        title="Оставить комментарий (только дев-стенд)"
        className="ml-auto flex items-center gap-1.5 rounded-full bg-violet-600 px-3 py-2 text-sm font-medium text-white shadow-lg hover:bg-violet-500 disabled:opacity-60"
      >
        <MessageSquarePlus className="h-4 w-4" />
        {busy ? 'Снимаю…' : 'Комментарий'}
      </button>
    </div>
  );
}
