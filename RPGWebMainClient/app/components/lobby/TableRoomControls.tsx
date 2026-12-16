'use client';

import type { ReactNode } from 'react';

import type { useTableRoom } from '@/app/services/hooks/useTableRoom';

const FIELD = 'w-full rounded border border-gray-700 bg-transparent px-2 py-1';
const BUTTON = 'rounded border border-gray-700 px-3 py-1 disabled:opacity-50';

function Toggle({ checked, onChange, title, hint }: {
  checked: boolean;
  onChange: (value: boolean) => void;
  title: string;
  hint: string;
}) {
  return (
    <label className="flex items-start gap-3">
      <input type="checkbox" className="mt-1" checked={checked} onChange={(event) => onChange(event.target.checked)} />
      <span>
        <span className="block text-sm font-medium text-white">{title}</span>
        <span className="block text-xs text-gray-400">{hint}</span>
      </span>
    </label>
  );
}

/** Ссылка, вход, музыка и проверка звука. Общая часть лобби и настроек игры. */
export function TableRoomControls({ control, autoHint, musicHint, extraButtons }: {
  control: ReturnType<typeof useTableRoom>;
  autoHint: string;
  musicHint: string;
  extraButtons?: ReactNode;
}) {
  const { room, table, busy } = control;
  const auto = Boolean(room?.auto_connect);
  const inside = Boolean(room?.inside);
  return (
    <>
      <input
        className={FIELD}
        value={control.roomUrl}
        onChange={(event) => control.setRoomUrl(event.target.value)}
        onBlur={control.remember}
        placeholder="https://peregovorka.mos.ru/room/…"
      />
      <input
        className={FIELD}
        value={control.password}
        onChange={(event) => control.setPassword(event.target.value)}
        onBlur={control.remember}
        placeholder={room?.has_password ? 'Пароль сохранён' : 'Пароль комнаты, если он задан'}
        type="password"
        autoComplete="off"
      />
      <Toggle
        checked={auto}
        onChange={(value) => void control.change({ auto_connect: value })}
        title="Подключаться автоматически"
        hint={autoHint}
      />
      <div className="flex flex-wrap gap-2">
        <button
          type="button"
          className="rounded bg-indigo-600 px-3 py-1 disabled:opacity-50"
          disabled={busy || auto || inside}
          onClick={() => void control.change({ inside: true })}
        >
          Войти
        </button>
        <button
          type="button"
          className={BUTTON}
          disabled={busy || auto || !inside}
          onClick={() => void control.change({ inside: false })}
        >
          Выйти
        </button>
        <button type="button" className={BUTTON} disabled={busy || control.testing} onClick={() => void control.test()}>
          Тест
        </button>
        {extraButtons}
      </div>
      <p className="text-gray-400">
        {table
          ? `${table.status_label}${table.status_detail ? ` — ${table.status_detail}` : ''}`
          : 'Не подключён'}
      </p>
      {room?.warning && <p className="text-amber-400">{room.warning}</p>}
      <Toggle
        checked={Boolean(room?.music_enabled)}
        onChange={(value) => void control.change({ music_enabled: value })}
        title="Музыка в Jitsi"
        hint={musicHint}
      />
      {control.testing && <p className="text-gray-400">Бот пишет статус в чат комнаты…</p>}
      {table?.test_report && (
        <p className="whitespace-pre-wrap rounded border border-gray-800 bg-gray-900/60 p-2 text-gray-300">
          {table.test_report}
        </p>
      )}
      {control.error && <p className="text-red-400">{control.error}</p>}
    </>
  );
}
