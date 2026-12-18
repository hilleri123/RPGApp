# Архитектура

## Состав системы

| Сервис | Каталог | Стек | Порт (dev) |
|--------|---------|------|-----------|
| API + WebSocket | [RPGdata/](../RPGdata) | FastAPI, SQLAlchemy, Alembic | 6601 |
| Веб-клиент | [RPGWebMainClient/](../RPGWebMainClient) | Next.js (App Router), zustand | 6602 |
| Telegram-бот | [telegram-bot/](../telegram-bot) | aiogram, aio-pika | — |
| PostgreSQL | — | сценарии, пользователи, кампании | 6603 |
| Redis | — | лобби, runtime сессий, launched-миры | 6606 |
| Общий вход `auth` | [go/cmd/auth/](../go/cmd/auth) | Go, схема `auth` в PostgreSQL | — |
| Переговорка `table` | [go/cmd/table/](../go/cmd/table) | Go, SQLite и файлы рядом, на российском сервере | — |
| Итоги игры `transcript` | [go/cmd/transcript/](../go/cmd/transcript) | Go, схема `transcript` в PostgreSQL, записи и PDF в своём томе | 6605 |
| Правила игр `rules` | [go/cmd/rules/](../go/cmd/rules) | Go, без базы: считает ход и возвращает операции | — |
| RabbitMQ | — | уведомления бота, сборка итогов | 6607 / 6608 |

`RPGdata` и `RPGWebMainClient` подключены как git-сабмодули (см. [.gitmodules](../.gitmodules)), поэтому у них своя история коммитов и свои ветки.

## Ключевое архитектурное решение: гибридное хранилище

Это главное, что нужно понять про проект. Состояние сессии живёт **в двух местах одновременно**.

**PostgreSQL** хранит долговременные данные: сценарии и все их сущности, пользователей, кампании, `game_session`, историю бросков, заявки на персонажей.

**Redis** хранит живой рантайм сессии — JSON-документ `SessionRuntimeState`: сцены, логи, действия, уведомления, аудио-очередь, что игроки уже увидели.

Ключ в Redis выбирается в [`_session_key()`](../RPGdata/app/managers/session/data_manager.py) (строка 30):

```python
def _session_key(self) -> str:
    if self.launched_scenario_id:
        return f"{LAUNCHED_KEY_PREFIX}:{self.launched_scenario_id}"
    return f"{SESSION_KEY_PREFIX}:{self.session_id}"
```

Для запущенного мира (`launched`) ключ привязан к **снимку сценария**, а не к сессии. Несколько сессий-«подходов» кампании работают с одним и тем же документом — так между эпизодами сохраняется общий мир. Легаси-путь `session:{id}` используется для сессий без launched-сценария.

Из этого раздвоения растёт целый класс дефектов — см. `BE-01`, `BE-06`, `BE-13` в [04-issues-backend.md](04-issues-backend.md).

## Чтение и запись полей сессии

`get_field` / `set_field` в [data_manager.py](../RPGdata/app/managers/session/data_manager.py) (строки 105–127) ведут себя **по-разному в зависимости от поля**, и это неочевидно:

| Тип поля | Примеры | Чтение | Запись |
|----------|---------|--------|--------|
| Runtime | `scenes`, `logs`, `actions`, `notifications` | Redis JSON path | Redis JSON path |
| Сущности с персистом | `npcs`, `characters`, `items` | Postgres через кеш | Postgres (`data` и `tags`) + сброс кеша |
| Остальные сущности | `locations`, `notes`, `counters`, `story_beats` | Postgres через кеш | **только сброс кеша, запись теряется** |

Последняя строка — источник багов: `set_field("locations", ...)` молча ничего не сохраняет.

`get_inner()` собирает композит `GameSessionInner` = рантайм из Redis + снимок сущностей из Postgres, с кешированием в `_entity_cache`.

## Поток данных сессии

```mermaid
flowchart TD
    Client["Клиент (мастер / игрок)"]
    Obs["Обсервер (без логина)"]
    WS["/session/ws/{id}"]
    ObsWS["/session-obs/ws/{code}"]
    Parse["SessionActionBase.parse_action"]
    Mgr["CurrentSessionManager"]
    Rules["Сервис правил (Go)"]
    Redis[("Redis JSON: launched:{id}")]
    PG[("PostgreSQL")]
    Build["build_master/player/observer_update"]

    Client -->|"JSON action"| WS
    WS --> Parse
    Parse --> Mgr
    Mgr -->|"сцена и состояние хода"| Rules
    Rules -->|"новое состояние и операции"| Mgr
    Mgr -->|"runtime-поля"| Redis
    Mgr -->|"data / tags сущностей"| PG
    Mgr -->|"список изменённых полей"| Build
    Build -->|"session_update"| Client
    Build -->|"observer_update"| ObsWS
    ObsWS --> Obs
```

Обработчик возвращает `(ok, fields)` — список изменённых полей. По нему собираются **разные payload-ы для разных ролей**, чтобы игрок не получил скрытые от него данные.

## WebSocket

Три эндпоинта:

| Эндпоинт | Файл | Аутентификация |
|----------|------|----------------|
| `/session/ws/{session_id}` | [session.py](../RPGdata/app/routes/websocket/session.py) | cookie `access_token` |
| `/lobby/ws/{lobby_id}` | [lobby.py](../RPGdata/app/routes/websocket/lobby.py) | cookie `access_token` |
| `/session-obs/ws/{code}` | [observers.py](../RPGdata/app/routes/websocket/observers.py) | **нет** — только знание кода |

Типы сообщений от сервера: `session_init`, `session_update`, `rpc_result`, `session_finished`, `session_not_found`, `session_return_to_lobby`.

Поверх сокета работает **RPC**: клиент добавляет `request_id`, сервер отвечает `rpc_result` — см. [ws_rpc.py](../RPGdata/app/routes/websocket/ws_rpc.py). Используется для `editor_config`, `validate_entity`, `list_replace_characters`.

Ролевые фильтры полей заданы в [managers/session/\_\_init\_\_.py](../RPGdata/app/managers/session/__init__.py): `MASTER_ALWAYS_FIELDS`, `PLAYER_ALWAYS_FIELDS`, `OBSERVER_ALWAYS_FIELDS`.

## Правила игр

Карточки и ходы каждой системы считает сервис [go/cmd/rules](../go/cmd/rules/main.go), по пакету на систему в [go/internal/rules](../go/internal/rules/). Систему называет `Scenario.rule_id_str`, полный список — в [systems.py](../RPGdata/app/rules/systems.py).

В игру сервис не пишет: на каждый шаг хода ядро отдаёт ему сцену и прежнее состояние, а он возвращает новое состояние и операции. Почему так и что будет, если он не ответил, — в [AGENTS.md](../AGENTS.md). Как написать свой ход — глава «Правила игр» [технической документации](src/chapters/35-rules/_index.tex).

**Клиент:** экраны системы лежат в [RPGWebMainClient/rules](../RPGWebMainClient/rules/), их подбирает `getRulesUI(rule_id_str)` ([uiRegistry.tsx](../RPGWebMainClient/app/rules/uiRegistry.tsx)). Нет своего экрана — показывается заглушка из [mock.tsx](../RPGWebMainClient/app/rules/mock.tsx).

## Конвейер perform_move (Dungeon World)

Самый сложный workflow в проекте. Фазы верхнего уровня хранятся в `workflow.stageKey`, а внутри фазы — под-шаги визарда в `workflow.stageData.wizard`.

```mermaid
flowchart LR
    setup["setup"] --> pre["pre_roll"]
    pre --> roll["roll"]
    roll --> post["post_roll"]
    post --> res["result"]

    subgraph preSub [pre_roll]
        declare["declare"] --> bonuses["bonuses"] --> aid["aid"]
    end

    subgraph postSub [post_roll]
        choose["choose"] --> manifest["change_manifest"] --> dmg["damage_roll"]
    end
```

Код — в [dungeonworld](../go/internal/rules/dungeonworld/): `perform_move.go` ведёт стадии, `move_state.go` описывает состояние, `changes.go` — заявку на урон, лечение и ресурсы.

Что важно знать экрану:

- Выбранные ходы лежат в `context.entry.moves[]` (массив), **не** в `entry.move`.
- Результат броска — в `context.entry.roll` (`dice`, `total`, `outcome`, `result_text`).
- `stageData.wizard.steps[]` несёт флаги `disabled`, `readonly`, `frozen`, `editable`, по которым экран решает, что показывать и что можно править.
- Строки заявки копятся в состоянии хода, а объекты меняются разом, когда мастер завершает ход.

## Аутентификация

Четыре способа входа, все заканчиваются httpOnly-куками `access_token` + `refresh_token`:

| Способ | Эндпоинт |
|--------|----------|
| Email + пароль | `POST /auth/login` |
| Регистрация | `POST /auth/register` |
| Telegram Mini App | `POST /auth/telegram` (валидация `initData`) |
| Magic-link | `POST /auth/link` (одноразовая ссылка из `auth`, 5 минут) |

Все защищённые эндпоинты читают токен **только из cookie** ([user.py](../RPGdata/app/auth/user.py)) — Bearer-заголовок не поддерживается.

## Telegram-бот

Бот вынесен в отдельный контейнер и **не имеет доступа к БД**. Он просит сервер по HTTP со своим токеном из `auth`, уведомления получает через RabbitMQ.

```mermaid
sequenceDiagram
    participant U as Пользователь
    participant B as telegram-bot
    participant A as auth
    participant API as RPGdata

    U->>B: /link
    B->>A: POST /links
    A-->>B: одноразовый токен (5 минут)
    B-->>U: ссылка для входа
    U->>API: POST /auth/link
    API->>A: POST /sessions
    A-->>API: учётная запись и токены
    API-->>U: куки входа
```

Права бота: `POST /links` в `auth`, `POST /bot/lobbies` и `PUT /bot/lobbies/{id}/topic` на сервере игры.

## Модель данных

Сценарные сущности (все в `app/models/scenario/`, у всех есть `scenario_id`): `story_beat`, `location`, `npc`, `game_item`, `player_character`, `note`, `counter`, `obstacle`, `scene_exposure`, `scenario_todo`.

Рантайм и мета: `game_session`, `campaign`, `scenario_party`, `player_seen`, `player`, `roll_record`, заявки на персонажей, пакеты сущностей и шаблоны.

**Сцены не хранятся в SQL.** Живые сцены — это `SceneInner` внутри Redis-документа. На этапе подготовки расстановка задаётся через `scene_exposure` на локациях и story beat'ах.

Миграции: 25 ревизий Alembic, единственная голова — `l1m2n3o4p5q6_roll_record`. Redis-схема миграциями не покрыта.

## Жизненный цикл игры

```
Prep-сценарий → Запуск (launched snapshot) → Лобби → Сессия (подход) → Завершение
                        ↑______________________________________|
                              мир сохраняется в Redis
```

При завершении подхода ([`finish_session`](../RPGdata/app/managers/session/__init__.py)) сессия деактивируется в Postgres, снимаются снимки персонажей, выполняется carryover кампании. Redis-ключ `launched:{id}` **не удаляется** — иначе потерялся бы общий мир; он живёт до явного закрытия launched-сценария.
