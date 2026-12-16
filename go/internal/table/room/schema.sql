-- Выполняется при каждом старте, поэтому только IF NOT EXISTS. Время — микросекунды от 1970 года.
-- Метка комнаты (label) для сервиса ничего не значит: «session:…» и «lobby:…» придумало ядро.
CREATE TABLE IF NOT EXISTS room (
    label    TEXT PRIMARY KEY,
    room_url TEXT NOT NULL,
    password TEXT NOT NULL DEFAULT '',
    keep     INTEGER NOT NULL, -- оставлять ли запись; в лобби она только для проверки
    music    INTEGER NOT NULL DEFAULT 0,
    auto     INTEGER NOT NULL DEFAULT 0
);

-- Один заход бота в комнату.
CREATE TABLE IF NOT EXISTS run (
    id          TEXT PRIMARY KEY,
    label       TEXT NOT NULL REFERENCES room (label) ON DELETE CASCADE ON UPDATE CASCADE,
    room_url    TEXT NOT NULL,
    status      TEXT NOT NULL, -- joining | lobby | live | stopping | ready | error
    detail      TEXT NOT NULL DEFAULT '',
    test_wanted INTEGER NOT NULL DEFAULT 0,
    test_report TEXT NOT NULL DEFAULT '',
    created_at  INTEGER NOT NULL,
    joined_at   INTEGER,
    left_at     INTEGER,
    rev         INTEGER NOT NULL DEFAULT 1, -- растёт с каждой правкой, о которой должно узнать ядро
    sent_rev    INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS run_label ON run (label, created_at);

CREATE TABLE IF NOT EXISTS participant (
    id         TEXT PRIMARY KEY,
    run_id     TEXT NOT NULL REFERENCES run (id) ON DELETE CASCADE,
    jitsi_id   TEXT NOT NULL,
    name       TEXT NOT NULL DEFAULT '',
    bind       TEXT NOT NULL DEFAULT '', -- кто это в игре; смысл знает ядро
    bind_label TEXT NOT NULL DEFAULT '',
    live_bytes INTEGER NOT NULL DEFAULT 0, -- кусок, который пишется сейчас
    live_ms    INTEGER NOT NULL DEFAULT 0,
    UNIQUE (run_id, jitsi_id)
);

CREATE TABLE IF NOT EXISTS segment (
    id             TEXT PRIMARY KEY,
    run_id         TEXT NOT NULL REFERENCES run (id) ON DELETE CASCADE,
    participant_id TEXT NOT NULL REFERENCES participant (id) ON DELETE CASCADE,
    file           TEXT NOT NULL, -- пусто, когда ядро подтвердило копию
    started_at     INTEGER NOT NULL,
    ended_at       INTEGER NOT NULL,
    bytes          INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS segment_run ON segment (run_id);

CREATE TABLE IF NOT EXISTS span (
    id            TEXT PRIMARY KEY,
    run_id        TEXT NOT NULL REFERENCES run (id) ON DELETE CASCADE,
    path          TEXT NOT NULL,
    started_at    INTEGER NOT NULL,
    ended_at      INTEGER NOT NULL,
    position_from REAL NOT NULL,
    position_to   REAL NOT NULL
);
CREATE INDEX IF NOT EXISTS span_run ON span (run_id);
