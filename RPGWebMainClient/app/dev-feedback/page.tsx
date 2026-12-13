'use client';

import { useEffect, useState } from 'react';
import { notFound } from 'next/navigation';
import { DevFeedbackForm } from '@/app/components/dev/DevFeedbackForm';
import { DEV_FEEDBACK_ENABLED, type DevFeedbackDraft } from '@/app/components/dev/devFeedbackDraft';

/** Окно комментария с дев-стенда: черновик (снимок и состояние) берётся у открывшего окна. */
export default function DevFeedbackPage() {
  const [draft, setDraft] = useState<DevFeedbackDraft | null | undefined>(undefined);
  const [saved, setSaved] = useState<string | null>(null);

  useEffect(() => {
    try {
      setDraft((window.opener as Window | null)?.__devFeedbackDraft ?? null);
    } catch {
      setDraft(null);
    }
  }, []);

  if (!DEV_FEEDBACK_ENABLED) notFound();

  return (
    <div className="min-h-screen bg-gray-950 p-4 text-gray-100">
      <h1 className="mb-3 text-base font-semibold">Комментарий с дев-стенда</h1>
      {saved ? (
        <div className="space-y-3 text-sm">
          <div className="text-emerald-300">Сохранено: {saved}</div>
          <button type="button" className="rounded bg-gray-800 px-3 py-1.5" onClick={() => window.close()}>
            Закрыть окно
          </button>
        </div>
      ) : draft === undefined ? (
        <div className="text-sm text-gray-400">Загрузка…</div>
      ) : draft === null ? (
        <div className="text-sm text-amber-300">
          Откройте эту форму кнопкой «Комментарий» на странице, которую хотите прокомментировать.
        </div>
      ) : (
        <DevFeedbackForm
          draft={draft}
          onDone={(folder) => {
            setSaved(folder);
            setTimeout(() => window.close(), 1500);
          }}
        />
      )}
    </div>
  );
}
