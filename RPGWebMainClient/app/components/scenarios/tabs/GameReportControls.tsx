'use client';

import { useCallback, useEffect, useState } from 'react';

type ReportState = {
  status: string | null;
  status_label: string;
  has_pdf: boolean;
  error: string | null;
};

const BUSY = new Set(['waiting', 'building']);

/** PDF с итогами подхода: статус, скачать, собрать и разослать заново. */
export function GameReportControls({ sessionId }: { sessionId: string }) {
  const [state, setState] = useState<ReportState | null>(null);
  const [error, setError] = useState('');
  const [working, setWorking] = useState(false);

  const load = useCallback(async () => {
    try {
      const response = await fetch(`/api/sessions/${sessionId}/report`, { credentials: 'include' });
      if (!response.ok) throw new Error('Не удалось узнать, что с итогами');
      setState(await response.json());
    } catch (exc) {
      setError(exc instanceof Error ? exc.message : 'Не удалось узнать, что с итогами');
    }
  }, [sessionId]);

  useEffect(() => {
    setState(null);
    setError('');
    void load();
  }, [load]);

  useEffect(() => {
    if (!state?.status || !BUSY.has(state.status)) return;
    const timer = setInterval(() => void load(), 5000);
    return () => clearInterval(timer);
  }, [state?.status, load]);

  async function download() {
    setError('');
    try {
      const response = await fetch(`/api/sessions/${sessionId}/report.pdf`, { credentials: 'include' });
      if (!response.ok) throw new Error('PDF ещё не собран');
      const blob = await response.blob();
      const url = URL.createObjectURL(blob);
      const link = document.createElement('a');
      const encoded = /filename\*=UTF-8''([^;]+)/.exec(response.headers.get('Content-Disposition') || '');
      link.href = url;
      link.download = encoded ? decodeURIComponent(encoded[1]) : 'итоги.pdf';
      link.click();
      URL.revokeObjectURL(url);
    } catch (exc) {
      setError(exc instanceof Error ? exc.message : 'Не удалось скачать PDF');
    }
  }

  async function rebuild() {
    setWorking(true);
    setError('');
    try {
      const response = await fetch(`/api/sessions/${sessionId}/report`, { method: 'POST', credentials: 'include' });
      if (!response.ok) {
        const body = await response.json().catch(() => null);
        throw new Error(body?.detail || 'Не удалось запустить сборку');
      }
      setState(await response.json());
    } catch (exc) {
      setError(exc instanceof Error ? exc.message : 'Не удалось запустить сборку');
    } finally {
      setWorking(false);
    }
  }

  const busy = !!state?.status && BUSY.has(state.status);
  return (
    <div className="flex flex-wrap items-center gap-2">
      <span className="text-gray-400">Итоги в PDF: {state ? state.status_label : '…'}</span>
      {state?.has_pdf && (
        <button type="button" className="rounded border border-gray-700 px-3 py-1" onClick={() => void download()}>
          Скачать PDF
        </button>
      )}
      <button
        type="button"
        className="rounded border border-gray-700 px-3 py-1 disabled:opacity-50"
        disabled={working || busy}
        onClick={() => void rebuild()}
        title="Собрать заново и разослать в Telegram: в группу, где создано лобби, иначе мастеру и игрокам в личку"
      >
        {busy ? 'Собирается…' : 'Собрать и разослать заново'}
      </button>
      {state?.status === 'error' && state.error && (
        <span className="w-full truncate text-red-400" title={state.error}>{state.error.split('\n')[0]}</span>
      )}
      {error && <span className="w-full text-red-400">{error}</span>}
    </div>
  );
}
