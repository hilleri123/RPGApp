'use client';

import { useCallback, useEffect, useRef, useState } from 'react';
import { ExternalLink, Loader2, Play, RotateCcw, Square } from 'lucide-react';
import { toast } from 'sonner';
import { Button } from '@/components/ui/button';
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle } from '@/components/ui/dialog';
import { scenariosApiService, type TestTable } from '@/app/services/api/scenario';
import { currentScreen, openTestWindow, testTableWindows } from '@/app/lib/testTableWindows';

const PLAYER_COUNTS = [1, 2, 3, 4];

/**
 * «Проверить в игре»: настоящий стол по этой заготовке с подставными игроками. Одно нажатие открывает
 * окно мастера и окна игроков. После конца пробной игры сервер стирает её целиком.
 */
export function TestTableButton({ scenarioId }: { scenarioId: string }) {
  const [table, setTable] = useState<TestTable | null>(null);
  const [open, setOpen] = useState(false);
  const [busy, setBusy] = useState(false);
  const [players, setPlayers] = useState(2);
  const [blocked, setBlocked] = useState(0);
  const windows = useRef<Window[]>([]);

  const refresh = useCallback(async () => {
    try {
      const { test_table } = await scenariosApiService.getTestTable(scenarioId);
      setTable(test_table);
    } catch {
      /* кнопка работает и без этого: новая игра сотрёт прежнюю */
    }
  }, [scenarioId]);

  useEffect(() => {
    void refresh();
  }, [refresh]);

  // Сколько игроков у найденной игры, столько и предложить. Только один раз на игру: иначе возврат в
  // редактор сбрасывал бы выбор мастера. Всех могли и выгнать, а игра без игроков не начнётся.
  const sessionId = table?.session_id;
  const seated = table?.players.length ?? 0;
  useEffect(() => {
    if (sessionId && seated > 0) setPlayers(seated);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [sessionId]);

  // Игру могли закончить из окна мастера: вернулись в редактор — узнали.
  useEffect(() => {
    if (!table) return;
    const onFocus = () => void refresh();
    window.addEventListener('focus', onFocus);
    return () => window.removeEventListener('focus', onFocus);
  }, [table, refresh]);

  const show = (t: TestTable, key?: string) => {
    let refused = 0;
    for (const w of testTableWindows(t, currentScreen())) {
      if (key && w.key !== key) continue;
      const opened = openTestWindow(t.session_id, w);
      if (opened) windows.current.push(opened);
      else refused++;
    }
    setBlocked(refused);
  };

  const closeWindows = () => {
    for (const w of windows.current) if (!w.closed) w.close();
    windows.current = [];
  };

  const start = async () => {
    setBusy(true);
    try {
      closeWindows();
      const { test_table } = await scenariosApiService.startTestTable(scenarioId, players);
      setTable(test_table);
      setOpen(true);
      if (test_table) show(test_table);
    } catch (e) {
      toast.error(e instanceof Error ? e.message : 'Не удалось начать пробную игру');
      void refresh();
    } finally {
      setBusy(false);
    }
  };

  const end = async () => {
    setBusy(true);
    try {
      await scenariosApiService.endTestTable(scenarioId);
      closeWindows();
      setTable(null);
      setOpen(false);
      toast.success('Пробная игра закончена, от неё ничего не осталось');
    } catch (e) {
      toast.error(e instanceof Error ? e.message : 'Не удалось закончить пробную игру');
    } finally {
      setBusy(false);
    }
  };

  return (
    <>
      <Button
        variant="outline"
        size="sm"
        className="shrink-0"
        disabled={busy}
        title="Открыть пробную игру: окно мастера и окна игроков. Ничего из неё не сохраняется"
        onClick={() => (table ? setOpen(true) : void start())}
      >
        {busy ? <Loader2 className="w-4 h-4 mr-1 animate-spin" /> : <Play className="w-4 h-4 mr-1" />}
        {table ? 'Пробная игра идёт' : 'Проверить в игре'}
      </Button>

      <Dialog open={open && table !== null} onOpenChange={setOpen}>
        <DialogContent className="max-w-md">
          <DialogHeader>
            <DialogTitle>Пробная игра</DialogTitle>
            <DialogDescription>
              Она идёт на копии сценария. Заготовка не изменится, а когда закончите, копия и всё сыгранное сотрутся.
              Правки сценария попадут в игру, только если начать её заново.
            </DialogDescription>
          </DialogHeader>

          {blocked > 0 ? (
            <p className="rounded-md border border-amber-700/50 bg-amber-950/40 px-3 py-2 text-sm text-amber-100">
              Браузер не дал открыть все окна сразу. Разрешите этому сайту всплывающие окна или откройте их здесь по одному.
            </p>
          ) : null}

          {table ? (
            <div className="space-y-2">
              <WindowRow title="Мастер" onOpen={() => show(table, 'master')} />
              {table.players.map((p) => (
                <WindowRow
                  key={p.user_id}
                  title={p.name}
                  hint={p.character_name ?? 'без персонажа'}
                  color={p.color}
                  onOpen={() => show(table, p.user_id)}
                />
              ))}
            </div>
          ) : null}

          <div className="flex flex-wrap items-center justify-between gap-2 pt-2">
            <div className="flex items-center gap-2">
              <label className="flex items-center gap-2 text-sm text-gray-300">
                Игроков
                <select
                  value={players}
                  onChange={(e) => setPlayers(Number(e.target.value))}
                  disabled={busy}
                  className="rounded-md border border-gray-700 bg-gray-800 px-2 py-1 text-white"
                >
                  {PLAYER_COUNTS.map((n) => <option key={n} value={n}>{n}</option>)}
                </select>
              </label>
              <Button variant="outline" size="sm" disabled={busy} onClick={() => void start()}>
                <RotateCcw className="w-4 h-4 mr-1" />
                Начать заново
              </Button>
            </div>
            <Button variant="destructive" size="sm" disabled={busy} onClick={() => void end()}>
              <Square className="w-4 h-4 mr-1" />
              Закончить
            </Button>
          </div>
        </DialogContent>
      </Dialog>
    </>
  );
}

function WindowRow({ title, hint, color, onOpen }: {
  title: string;
  hint?: string;
  color?: string | null;
  onOpen: () => void;
}) {
  return (
    <div className="flex items-center gap-3 rounded-md border border-gray-700 px-3 py-2">
      <span className="h-3 w-3 shrink-0 rounded-full bg-gray-500" style={color ? { backgroundColor: color } : undefined} />
      <div className="min-w-0 flex-1">
        <div className="truncate text-sm text-white">{title}</div>
        {hint ? <div className="truncate text-xs text-gray-400">{hint}</div> : null}
      </div>
      <Button variant="ghost" size="sm" onClick={onOpen}>
        <ExternalLink className="w-4 h-4 mr-1" />
        Открыть
      </Button>
    </div>
  );
}
