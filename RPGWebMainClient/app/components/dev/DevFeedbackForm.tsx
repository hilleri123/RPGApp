'use client';

import { useState } from 'react';
import type { DevFeedbackDraft } from './devFeedbackDraft';
import { sendDevFeedback } from './devFeedbackDraft';

/** Форма комментария: заголовок, текст, превью снимка. */
export function DevFeedbackForm({ draft, onDone }: { draft: DevFeedbackDraft; onDone: (folder: string) => void }) {
  const [title, setTitle] = useState('');
  const [text, setText] = useState('');
  const [sending, setSending] = useState(false);
  const [error, setError] = useState<string | null>(null);

  const submit = async () => {
    setSending(true);
    setError(null);
    try {
      onDone(await sendDevFeedback(draft, title.trim(), text.trim()));
    } catch (e: any) {
      setError(e?.message ?? 'Не отправилось');
    } finally {
      setSending(false);
    }
  };

  return (
    <div className="flex flex-col gap-2 text-sm text-gray-100">
      <div className="text-xs text-gray-400 break-all">{draft.url}</div>
      <input
        autoFocus
        value={title}
        onChange={(e) => setTitle(e.target.value)}
        placeholder="Заголовок"
        className="rounded border border-gray-700 bg-gray-900 px-2 py-1.5"
      />
      <textarea
        value={text}
        onChange={(e) => setText(e.target.value)}
        placeholder="Что не так, что ожидалось, что сделать"
        rows={7}
        className="rounded border border-gray-700 bg-gray-900 px-2 py-1.5"
      />
      {draft.screenshot ? (
        <img src={draft.screenshot} alt="Снимок" className="max-h-56 w-full object-contain rounded border border-gray-800" />
      ) : (
        <div className="text-xs text-amber-400">Снимок не получился — комментарий уйдёт без него.</div>
      )}
      <div className="text-[11px] text-gray-500">
        Вместе с комментарием уйдут адрес, состояние сессии и ошибки консоли за последние 10 минут.
      </div>
      {error && <div className="text-xs text-red-400">{error}</div>}
      <button
        type="button"
        disabled={sending || (!title.trim() && !text.trim())}
        onClick={() => void submit()}
        className="rounded bg-violet-600 px-3 py-1.5 font-medium hover:bg-violet-500 disabled:opacity-50"
      >
        {sending ? 'Отправляю…' : 'Отправить'}
      </button>
    </div>
  );
}
