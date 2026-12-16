-- Выполняется при каждом старте, поэтому только IF NOT EXISTS.
CREATE TABLE IF NOT EXISTS account (
    id            uuid PRIMARY KEY,
    name          text NOT NULL,
    email         text UNIQUE,
    password_hash text,
    telegram_id   bigint UNIQUE,
    username      text UNIQUE,
    created_at    timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS account_name ON account (name);

-- Вход человека. Токен обновления хранится хешем: из копии базы им не войти.
CREATE TABLE IF NOT EXISTS session (
    id         uuid PRIMARY KEY,
    account_id uuid NOT NULL REFERENCES account (id) ON DELETE CASCADE,
    token_hash bytea NOT NULL UNIQUE,
    created_at timestamptz NOT NULL DEFAULT now(),
    expires_at timestamptz NOT NULL
);
CREATE INDEX IF NOT EXISTS session_account ON session (account_id);

-- Одноразовые ссылки входа от бота.
CREATE TABLE IF NOT EXISTS login_link (
    token_hash bytea PRIMARY KEY,
    person     jsonb NOT NULL,
    expires_at timestamptz NOT NULL
);
