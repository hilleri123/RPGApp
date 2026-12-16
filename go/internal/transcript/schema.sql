-- Выполняется при каждом старте, поэтому только IF NOT EXISTS.

-- Игра и её итоги. Ключ — id сессии в ядре.
CREATE TABLE IF NOT EXISTS game (
    session_id       uuid PRIMARY KEY,
    -- Игру прервали или удалили: записи стёрты, новые не принимаются.
    erased           boolean NOT NULL DEFAULT false,
    -- '' итоги не заказаны | waiting ждём речь | recap ждём пересказ | building | ready | sent | empty | error
    status           text NOT NULL DEFAULT '',
    error            text NOT NULL DEFAULT '',
    -- Мастер решил не ждать помощника.
    skip_ai          boolean NOT NULL DEFAULT false,
    requested_at     timestamptz,
    checked_at       timestamptz,
    -- Ход игры без речи, как его отдало ядро.
    course           jsonb,
    recap            text,
    recap_source     text NOT NULL DEFAULT '',
    recap_claimed_at timestamptz,
    recap_attempts   int NOT NULL DEFAULT 0,
    -- Номер сборки. Пока PDF собирался, итоги могли заказать заново.
    build            uuid,
    file_name        text NOT NULL DEFAULT '', -- пусто: файла нет
    built_at         timestamptz,
    sent_at          timestamptz,
    sent_to          bigint[] NOT NULL DEFAULT '{}'
);

-- Заход бота в комнату. Ведёт его сервис стола, здесь копия с теми же id.
CREATE TABLE IF NOT EXISTS run (
    id         uuid PRIMARY KEY,
    session_id uuid NOT NULL REFERENCES game ON DELETE CASCADE,
    room_url   text NOT NULL,
    status     text NOT NULL, -- joining | lobby | live | stopping | ready | error
    detail     text NOT NULL DEFAULT '',
    created_at timestamptz NOT NULL,
    joined_at  timestamptz,
    left_at    timestamptz,
    waiting    int NOT NULL DEFAULT 0 -- кусков записи, которые ещё не доехали
);
CREATE INDEX IF NOT EXISTS run_session ON run (session_id);

CREATE TABLE IF NOT EXISTS participant (
    id           uuid PRIMARY KEY,
    run_id       uuid NOT NULL REFERENCES run ON DELETE CASCADE,
    jitsi_id     text NOT NULL,
    display_name text NOT NULL DEFAULT '',
    bind         text NOT NULL DEFAULT '' -- master | character:<id> | observer:<код>
);
CREATE INDEX IF NOT EXISTS participant_run ON participant (run_id);

-- Кусок записи одного человека. Файл — segments/<id>.ogg.
CREATE TABLE IF NOT EXISTS segment (
    id             uuid PRIMARY KEY,
    run_id         uuid NOT NULL REFERENCES run ON DELETE CASCADE,
    participant_id uuid NOT NULL REFERENCES participant ON DELETE CASCADE,
    started_at     timestamptz NOT NULL,
    ended_at       timestamptz NOT NULL,
    bytes          bigint NOT NULL,
    status         text NOT NULL DEFAULT 'pending', -- pending | transcribing | ready | error
    error          text NOT NULL DEFAULT '',
    claimed_at     timestamptz,
    attempts       int NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS segment_run ON segment (run_id);
CREATE INDEX IF NOT EXISTS segment_work ON segment (attempts, started_at) WHERE status IN ('pending', 'transcribing');

CREATE TABLE IF NOT EXISTS utterance (
    id         uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    segment_id uuid NOT NULL REFERENCES segment ON DELETE CASCADE,
    text       text NOT NULL,
    confidence double precision,
    started_at timestamptz NOT NULL,
    ended_at   timestamptz NOT NULL
);
CREATE INDEX IF NOT EXISTS utterance_segment ON utterance (segment_id);

-- Какая песня звучала в комнате и какой её кусок.
CREATE TABLE IF NOT EXISTS music (
    id             uuid PRIMARY KEY,
    run_id         uuid NOT NULL REFERENCES run ON DELETE CASCADE,
    path           text NOT NULL,
    started_at     timestamptz NOT NULL,
    ended_at       timestamptz NOT NULL,
    position_start double precision NOT NULL,
    position_end   double precision NOT NULL
);
CREATE INDEX IF NOT EXISTS music_run ON music (run_id);

-- Событие пишется вместе с тем, о чём оно, и уходит в брокер отдельно.
CREATE TABLE IF NOT EXISTS outbox (
    id    bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    queue text NOT NULL,
    body  jsonb NOT NULL
);

-- Когда помощник заходил в последний раз.
CREATE TABLE IF NOT EXISTS helper (
    one     boolean PRIMARY KEY DEFAULT true CHECK (one),
    seen_at timestamptz NOT NULL
);
