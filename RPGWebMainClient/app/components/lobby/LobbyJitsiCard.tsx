'use client';

import { TableRoomControls } from '@/app/components/lobby/TableRoomControls';
import { useTableRoom } from '@/app/services/hooks/useTableRoom';
import { formatTalk, formatWeight } from '@/app/services/utils/recording';

export function LobbyJitsiCard({ lobbyId }: { lobbyId: string }) {
  const control = useTableRoom('lobby', lobbyId);
  const table = control.table;

  return (
    <section className="rounded-lg border border-gray-800 bg-gray-950 p-4 space-y-3 text-sm text-gray-200">
      <div>
        <h2 className="text-base font-medium text-white">Jitsi</h2>
        <p className="text-xs text-gray-400">
          Ссылка и музыка перейдут в подход. Здесь запись только для проверки: в сессию и в сценарий она не попадает.
        </p>
      </div>
      <TableRoomControls
        control={control}
        autoHint="Бот сам входит в комнату. Галка переходит в подход."
        musicHint="В подходе очередь сессии пойдёт в комнату, а не в браузер."
      />
      <div>
        <div className="text-sm font-medium text-white">Проверка записи</div>
        <p className="text-gray-400">Всего {formatWeight(table?.bytes ?? 0)}</p>
        <ul className="mt-2 space-y-1">
          {(table?.participants ?? []).map((row) => (
            <li key={row.id}>
              {row.display_name || 'участник'}: {formatWeight(row.bytes)}, говорил {formatTalk(row.seconds)}
            </li>
          ))}
        </ul>
      </div>
    </section>
  );
}
