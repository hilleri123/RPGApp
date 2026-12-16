'use client';

import { useCallback, useEffect, useState } from 'react';

import { TableRoomControls } from '@/app/components/lobby/TableRoomControls';
import { tableApi, type TableParticipant, type TableRun } from '@/app/services/api/table';
import { useSessionWebSocket } from '@/app/services/hooks/useSessionWebSocket';
import { useTableRoom } from '@/app/services/hooks/useTableRoom';
import type { Player } from '@/app/services/types/lobby';
import { formatTalk, formatWeight } from '@/app/services/utils/recording';

function clock(value: string | null | undefined) {
  if (!value) return '';
  const date = new Date(value);
  if (Number.isNaN(date.getTime())) return value;
  return date.toLocaleTimeString('ru-RU', { hour: '2-digit', minute: '2-digit' });
}

function playerLabel(player: Player) {
  const person = player.name || player.user?.full_name || 'игрок';
  const character = player.character?.name;
  return character ? `${person} — ${character}` : person;
}

export function TableBotPanel({ sessionId }: { sessionId: string }) {
  const { session, observers: liveObservers } = useSessionWebSocket(sessionId);
  const observers = liveObservers ?? [];
  const players = (session?.players ?? []).filter((player) => player.character_id);
  const control = useTableRoom('session', sessionId);
  const live = control.table;
  const [runs, setRuns] = useState<TableRun[]>([]);
  const [selectedId, setSelectedId] = useState<string | null>(null);
  const [error, setError] = useState('');
  const [unread, setUnread] = useState('');
  const [drafting, setDrafting] = useState(false);

  const reload = useCallback(async () => {
    try {
      setRuns(await tableApi.runs(sessionId));
      setUnread('');
    } catch (exc) {
      setUnread(exc instanceof Error ? exc.message : 'Не удалось прочитать запись');
    }
  }, [sessionId]);

  useEffect(() => {
    void reload();
    const timer = setInterval(() => void reload(), 5000);
    return () => clearInterval(timer);
  }, [reload]);

  async function recap() {
    setDrafting(true);
    setError('');
    try {
      await tableApi.recap(sessionId);
      await reload();
    } catch (exc) {
      setError(exc instanceof Error ? exc.message : 'Не удалось собрать черновик');
    } finally {
      setDrafting(false);
    }
  }

  // Заход, который идёт сейчас, сервис знает лучше ядра: туда запись ещё доезжает.
  const ids = runs.map((run) => run.id);
  if (live && !ids.includes(live.id)) ids.push(live.id);
  const shownId = selectedId && ids.includes(selectedId) ? selectedId : ids[ids.length - 1];
  const stored = runs.find((run) => run.id === shownId);
  const isLive = live !== null && live.id === shownId;
  const weightById = new Map((stored?.stats.participants ?? []).map((row) => [row.participant_id, row]));
  const people = isLive ? live.participants : (stored?.participants ?? []).map((row) => ({
    ...row, bytes: weightById.get(row.id)?.bytes ?? 0, seconds: weightById.get(row.id)?.seconds ?? 0,
  }));

  function personName(row: TableParticipant) {
    const jitsi = row.display_name || row.jitsi_id || 'участник';
    return row.bind_label && row.bind_label !== jitsi ? `${jitsi} — ${row.bind_label}` : jitsi;
  }

  function bind(participantId: string, value: string) {
    const [kind, id] = value.split(':');
    const label = kind === 'master' ? 'Мастер'
      : kind === 'observer' ? `Наблюдатель ${id}`
        : players.find((player) => String(player.character_id) === id)?.character?.name ?? '';
    void control.bind(participantId, value, label);
  }

  const names = new Map([...(stored?.participants ?? []), ...people].map((row) => [row.id, personName(row)]));
  const choices = new Map([
    ['', 'Не сопоставлен'],
    ['master', `Мастер${session?.master?.full_name ? ` — ${session.master.full_name}` : ''}`],
    ...players.map((player): [string, string] => [`character:${player.character_id}`, playerLabel(player)]),
    ...observers.map((observer): [string, string] => [`observer:${observer.code}`, `Наблюдатель ${observer.code}`]),
  ]);

  return (
    <div className="space-y-4 text-sm text-gray-200">
      <TableRoomControls
        control={control}
        autoHint="Бот сам входит в комнату и возвращается, если связь оборвалась."
        musicHint="Стол включает микрофон, и комната слышит очередь сессии."
        extraButtons={(
          <button type="button" className="rounded border border-gray-700 px-3 py-1 disabled:opacity-50" disabled={drafting || !runs.length} onClick={() => void recap()}>
            Черновик истории
          </button>
        )}
      />
      <div>
        <div className="text-sm font-medium text-white">Запись</div>
        {ids.length > 0 && (
          <div className="mt-2 flex flex-wrap gap-1">
            {ids.map((id, index) => (
              <button
                key={id}
                type="button"
                className={`rounded px-2 py-1 ${shownId === id ? 'bg-indigo-600 text-white' : 'border border-gray-700 text-gray-300'}`}
                onClick={() => setSelectedId(id)}
              >
                Запуск {index + 1}
              </button>
            ))}
          </div>
        )}
        <p className="text-gray-400">Всего {formatWeight(isLive ? live.bytes : stored?.stats.bytes ?? 0)}</p>
        {(stored?.music?.length ?? 0) > 0 && (
          <ul className="mt-1 space-y-1 text-gray-400">
            {stored?.music?.map((row, index) => (
              <li key={`${row.path}-${index}`}>
                {row.path}: {formatTalk(row.position_start)} – {formatTalk(row.position_end)}
              </li>
            ))}
          </ul>
        )}
        {people.length > 0 && (
          <ul className="mt-2 space-y-2">
            {people.map((row) => (
              <li key={row.id} className="flex flex-wrap items-center gap-2">
                <span className="min-w-0 flex-1">
                  <span className="text-white">{row.display_name || 'участник'}</span>
                  <span className="text-gray-400">
                    {': '}{formatWeight(row.bytes)}, говорил {formatTalk(row.seconds)}
                  </span>
                </span>
                <select
                  className="rounded border border-gray-700 bg-gray-950 px-2 py-1"
                  value={row.bind}
                  onChange={(event) => bind(row.id, event.target.value)}
                >
                  {[...choices].map(([value, text]) => <option key={value} value={value}>{text}</option>)}
                  {!choices.has(row.bind) && <option value={row.bind}>{row.bind_label || row.bind}</option>}
                </select>
              </li>
            ))}
          </ul>
        )}
      </div>
      {(error || unread) && <p className="text-red-400">{error || unread}</p>}
      {!!stored?.utterances.length && (
        <ul className="max-h-64 space-y-1 overflow-auto">
          {stored.utterances.map((line) => (
            <li key={line.id}>
              <span className="text-gray-500">{clock(line.real_started_at)}</span>
              {line.game_time ? <span className="text-gray-500"> · {line.game_time.replace('T', ' ')}</span> : null}
              {' '}
              <span className="text-gray-300">{names.get(line.participant_id ?? '') || 'участник'}:</span>
              {' '}
              {line.text}
            </li>
          ))}
        </ul>
      )}
      {stored?.recap && (
        <div className="whitespace-pre-wrap border-t border-gray-800 pt-2">
          {stored.recap.text}
          {stored.recap.images?.map((image, index) => (
            <div key={index} className="mt-2">
              {image.url ? <img src={image.url} alt="" className="max-h-48 rounded" /> : <p className="text-gray-500">{image.prompt}</p>}
              {image.error && <p className="text-gray-500">{image.error}</p>}
            </div>
          ))}
        </div>
      )}
    </div>
  );
}
