'use client';

import { useEffect, useRef, useState } from 'react';
import { Button } from '@/components/ui/button';
import { useScenario } from '../ScenarioContext';

type State = { ready: boolean; busy: boolean; lines: { Role: string; Text: string }[] | null };

export function AssistantChat() {
  const { scenarioId, todos, reloadTodos, reloadScenario } = useScenario();
  const [state, setState] = useState<State>();
  const [secret, setSecret] = useState('');
  const [message, setMessage] = useState('');
  const [selected, setSelected] = useState<string[]>([]);
  const [error, setError] = useState('');
  const [sending, setSending] = useState(false);
  const [hidden, setHidden] = useState(false);
  const log = useRef<HTMLDivElement>(null);
  const seq = useRef(0);
  const pending = todos.filter(t => !t.is_done);
  const ids = pending.filter(t => selected.includes(t.id)).map(t => t.id);
  const busy = sending || state?.busy;
  const url = '/api/scenarios/' + scenarioId + '/assistant';

  async function sync(action?: string) {
    const current = ++seq.current;
    if (action) setSending(true);
    try {
      const res = await fetch(url, action ? {
        method: 'POST', headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ action, ...(action === 'save' ? { secret } : {}),
          ...(action === 'run' ? { message: message.trim(), ids } : {}) }),
      } : { cache: 'no-store' });
      if (current !== seq.current) return;
      if (res.status === 403) { setHidden(true); return; }
      if (res.status === 409) {
        void reloadTodos();
        throw new Error('Проверьте ключ, список комментариев и текущую работу.');
      }
      if (!res.ok) throw new Error('Чат недоступен. Код ' + res.status);
      const next: State = await res.json();
      if (current !== seq.current) return;
      if (state?.busy && !next.busy) { void reloadTodos(); void reloadScenario(); }
      setState(next);
      setError('');
      if (action === 'save') setSecret('');
      if (action === 'run') { setMessage(''); setSelected([]); }
    } catch (e) {
      if (current === seq.current) setError(e instanceof Error ? e.message : 'Ошибка связи');
    } finally {
      if (action) setSending(false);
    }
  }

  useEffect(() => { void sync(); }, [url]);
  useEffect(() => {
    if (!state?.busy || sending) return;
    const timer = window.setInterval(() => void sync(), 1500);
    return () => window.clearInterval(timer);
  }, [state?.busy, sending, url]);
  useEffect(() => {
    if (log.current) log.current.scrollTop = log.current.scrollHeight;
  }, [state?.lines?.at(-1)?.Text]);

  if (hidden) return null;
  return (
    <details className="rounded-lg border border-indigo-500/40 bg-indigo-950/20 p-3 text-sm text-gray-200">
      <summary className="cursor-pointer font-medium">Помощник DeepSeek {state?.busy && '· в работе'}</summary>
      <div className="mt-3 space-y-3">
        <p className="text-xs text-gray-400">
          DeepSeek получит выбранные комментарии, переписку и данные сценария по запросу.
          Помощник может сразу менять карточки. Расходы оплачиваются с вашего ключа.
          Ключ и чат хранятся в памяти сервиса до 12 часов. Снимки экрана не передаются.
        </p>
        {state?.ready ? (
          <button type="button" className="text-xs underline" disabled={busy} onClick={() => sync('forget')}>Удалить ключ DeepSeek</button>
        ) : (
          <div className="flex gap-2">
            <input type="password" autoComplete="off" placeholder="API-ключ DeepSeek" aria-label="API-ключ DeepSeek"
              className="min-w-0 flex-1 rounded border border-white/20 bg-transparent px-2"
              value={secret} onChange={e => setSecret(e.target.value)} />
            <Button size="sm" disabled={busy || !secret.trim()} onClick={() => sync('save')}>Сохранить</Button>
          </div>
        )}
        <div ref={log} role="log" className="max-h-72 space-y-2 overflow-auto">
          {state?.lines?.map((line,i) => (
            <div key={i} className={'whitespace-pre-wrap break-words rounded px-2 py-1 ' +
              (line.Role === 'user' ? 'ml-6 bg-indigo-800/40' : line.Role === 'status' ? 'text-xs text-gray-400' : 'mr-6 bg-white/5')}>
              {line.Role === 'user' ? 'Вы · ' : line.Role === 'assistant' ? 'DeepSeek · ' : ''}{line.Text}
            </div>
          ))}
        </div>
        {pending.length > 0 && (
          <fieldset disabled={busy} className="space-y-1">
            <label className="flex gap-2 font-medium">
              <input type="checkbox" checked={ids.length === pending.length}
                onChange={e => setSelected(e.target.checked ? pending.map(t => t.id) : [])} />
              Все открытые ({pending.length})
            </label>
            <div className="max-h-40 overflow-auto">
              {pending.map(t => (
                <label key={t.id} className="flex items-start gap-2 py-1">
                  <input className="mt-1" type="checkbox" checked={ids.includes(t.id)}
                    onChange={e => setSelected(e.target.checked ? [...ids,t.id] : ids.filter(id => id !== t.id))} />
                  <span className="break-words">{t.element_name && t.element_name + ' · '}{t.text}</span>
                </label>
              ))}
            </div>
          </fieldset>
        )}
        <textarea value={message} maxLength={2000} onChange={e => setMessage(e.target.value)}
          className="w-full rounded border border-white/20 bg-transparent p-2" placeholder="Сообщение или уточнение к выбранным заданиям" />
        {state?.busy ? (
          <Button size="sm" disabled={sending} onClick={() => sync('stop')}>Остановить без отмены правок</Button>
        ) : (
          <Button size="sm" disabled={busy || !state?.ready || ids.length > 100 || (!ids.length && !message.trim())}
            onClick={() => sync('run')}>{ids.length ? 'В работу · ' + ids.length : 'Отправить'}</Button>
        )}
        {ids.length > 100 && <p>Выберите до 100 комментариев за раз.</p>}
        {error && <p role="alert" className="text-red-300">{error} <button type="button" onClick={() => sync()}>Обновить</button></p>}
      </div>
    </details>
  );
}
