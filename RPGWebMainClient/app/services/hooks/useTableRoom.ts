'use client';

import { useCallback, useEffect, useMemo, useRef, useState } from 'react';

import { TableRoomClient, type TableRoom, type TableRoomPatch } from '@/app/services/api/table';

const EMPTY_LINK = 'https://peregovorka.mos.ru/room/';

/** Комната Переговорки у мастера: что в ней сейчас и её настройки. Одна и та же в лобби и в игре. */
export function useTableRoom(kind: 'session' | 'lobby', id: string) {
  const client = useMemo(() => new TableRoomClient(kind, id), [kind, id]);
  const [room, setRoom] = useState<TableRoom | null>(null);
  const [draftUrl, setDraftUrl] = useState<string | null>(null);
  const [draftPassword, setDraftPassword] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  // Ошибка опроса уходит сама, как только сервис ответил. Отказ на действие мастера остаётся.
  const [silence, setSilence] = useState('');
  const [testing, setTesting] = useState(false);
  const lastReport = useRef('');
  const actions = useRef(0);

  const reload = useCallback(async () => {
    const started = actions.current;
    try {
      const next = await client.view();
      // Пока ответ шёл, мастер что-то переключил: старый вид вернул бы галку назад.
      if (started === actions.current) setRoom(next);
      setSilence('');
    } catch (exc) {
      setSilence(exc instanceof Error ? exc.message : 'Не удалось прочитать комнату');
    }
  }, [client]);

  useEffect(() => {
    void reload();
    const timer = setInterval(() => void reload(), 3000);
    return () => clearInterval(timer);
  }, [reload]);

  const report = room?.table?.test_report ?? '';
  useEffect(() => {
    if (testing && report && report !== lastReport.current) setTesting(false);
  }, [testing, report]);

  async function run(action: () => Promise<TableRoom>): Promise<boolean> {
    actions.current += 1;
    setBusy(true);
    setError('');
    try {
      setRoom(await action());
      return true;
    } catch (exc) {
      setError(exc instanceof Error ? exc.message : 'Не получилось');
      return false;
    } finally {
      actions.current += 1;
      setBusy(false);
    }
  }

  const drafts = (): TableRoomPatch => ({
    ...(draftUrl !== null && { room_url: draftUrl.trim() }),
    ...(draftPassword !== null && { password: draftPassword.trim() }),
  });

  /** Меняет настройки. Набранные, но ещё не сохранённые ссылка и пароль уходят вместе с ними. */
  async function change(patch: TableRoomPatch) {
    const sent = drafts();
    if (await run(() => client.change({ ...sent, ...patch }))) {
      setDraftUrl((current) => (current?.trim() === sent.room_url ? null : current));
      setDraftPassword((current) => (current?.trim() === sent.password ? null : current));
    }
  }

  /** Ушли из поля: недописанную ссылку не трогаем, чтобы не ругаться раньше времени. */
  function remember() {
    const link = draftUrl ?? room?.room_url ?? '';
    if ((draftUrl !== null || draftPassword !== null) && /\/room\/[^/?#]+/.test(link)) void change({});
  }

  async function test() {
    lastReport.current = report;
    setTesting(true);
    const sent = drafts();
    const done = await run(async () => {
      if (Object.keys(sent).length) await client.change(sent);
      return client.test();
    });
    if (!done) setTesting(false);
  }

  return {
    room,
    table: room?.table ?? null,
    roomUrl: draftUrl ?? (room?.room_url || EMPTY_LINK),
    password: draftPassword ?? '',
    setRoomUrl: setDraftUrl,
    setPassword: setDraftPassword,
    error: error || silence,
    busy,
    testing,
    change,
    remember,
    test,
    bind: (participantId: string, bind: string, label: string) => run(() => client.bind(participantId, bind, label)),
  };
}
