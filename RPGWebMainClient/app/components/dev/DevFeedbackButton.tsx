'use client';

import { useEffect, useRef, useState } from 'react';
import { MessageSquarePlus, X } from 'lucide-react';
import { captureViewport } from '@/app/lib/captureViewport';
import { useAuth } from '@/app/services/hooks/useAuth';
import { installDevConsoleBuffer } from './devConsoleBuffer';
import { collectDevFeedbackMeta, DEV_FEEDBACK_ENABLED, type DevFeedbackDraft } from './devFeedbackDraft';
import { DevFeedbackForm } from './DevFeedbackForm';
import { captureMoment, markPointer, trackPointer, type DevFeedbackMoment } from './devFeedbackMoment';

const ROOT_ID = 'dev-feedback-root';
/** Клавиша комментария: мышь и фокус остаются, где были, и сломанное состояние попадает в снимок. */
const HOTKEY = 'F8';

if (DEV_FEEDBACK_ENABLED) {
  installDevConsoleBuffer();
  trackPointer();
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
  const busyRef = useRef(false);
  const userRef = useRef(user);
  userRef.current = user;
  const openRef = useRef<((trigger: DevFeedbackMoment['trigger']) => Promise<void>) | null>(null);

  useEffect(() => {
    if (!DEV_FEEDBACK_ENABLED) return;
    const onKey = (e: KeyboardEvent) => {
      if (e.key !== HOTKEY || e.repeat) return;
      if (window.location.pathname.startsWith('/dev-feedback')) return;
      e.preventDefault();
      e.stopPropagation();
      void openRef.current?.('hotkey');
    };
    window.addEventListener('keydown', onKey, { capture: true });
    return () => window.removeEventListener('keydown', onKey, { capture: true });
  }, []);

  useEffect(() => {
    if (!saved) return;
    const t = setTimeout(() => setSaved(null), 4000);
    return () => clearTimeout(t);
  }, [saved]);

  if (!DEV_FEEDBACK_ENABLED) return null;

  const open = async (trigger: DevFeedbackMoment['trigger']) => {
    if (busyRef.current) return;
    // До всякого await: пока наведение, фокус и введённый текст на месте.
    const moment = captureMoment(trigger);
    busyRef.current = true;
    setBusy(true);
    try {
      const raw = await captureViewport([ROOT_ID]);
      const screenshot = trigger === 'hotkey' ? await markPointer(raw, moment.pointer) : raw;
      const meta = { ...collectDevFeedbackMeta(userRef.current ?? null), moment };
      const draft: DevFeedbackDraft = { url: window.location.href, screenshot, meta };
      window.__devFeedbackDraft = draft;
      const popup = window.open('/dev-feedback', 'dev-feedback', 'width=560,height=720');
      if (!popup) setInline(draft);
    } finally {
      busyRef.current = false;
      setBusy(false);
    }
  };
  openRef.current = open;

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
        onClick={() => void open('button')}
        disabled={busy}
        title={`Оставить комментарий (только дев-стенд). ${HOTKEY} — не трогая мышь: снимок с наведением и полем в фокусе`}
        className="ml-auto flex items-center gap-1.5 rounded-full bg-violet-600 px-3 py-2 text-sm font-medium text-white shadow-lg hover:bg-violet-500 disabled:opacity-60"
      >
        <MessageSquarePlus className="h-4 w-4" />
        {busy ? 'Снимаю…' : `Комментарий · ${HOTKEY}`}
      </button>
    </div>
  );
}
