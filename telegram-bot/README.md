# telegram-bot

Отдельный сервис Telegram-бота. Просит сервер по HTTP, а уведомления получает через RabbitMQ.

## Команды

| Команда | Где | Действие |
|---------|-----|----------|
| `/start` | личка | Инструкция |
| `/link` | личка | Одноразовая ссылка входа (токен выдаёт сервис `auth`) |
| `/создать_лобби Название @p1 @p2` | группа | Создать лобби на бэке и разослать ссылки в ЛС |

## Env

| Переменная | Описание |
|------------|----------|
| `BOT_TOKEN` | Токен Telegram-бота |
| `WEB_CLIENT_URL` | База URL фронта для `/auth/link` |
| `RABBIT_URL` | Например `amqp://rpg:rpg@rabbitmq:5672/`; только уведомления |
| `API_URL`, `AUTH_URL` | Сервер игры и сервис входа; по умолчанию адреса внутри compose |
| `AUTH_SECRET_BOT` | Секрет бота для сервиса входа |

## Как бот ходит на сервер

По HTTP внутри compose, со своим коротким токеном от сервиса `auth` (`POST /oauth/token`, имя `telegram-bot`,
секрет `AUTH_SECRET_BOT`). С этим токеном можно только три вещи:

| Запрос | Куда | Что делает |
|--------|------|------------|
| `POST /links` | `auth` | одноразовая ссылка входа, 5 минут |
| `POST /bot/lobbies` | сервер игры | создать лобби и пригласить игроков |
| `PUT /bot/lobbies/{id}/topic` | сервер игры | привязать тему форума |

## Локально

```bash
docker compose -f compose.dev.yml up telegram-bot rabbitmq app auth
```


## Notifications (backend -> bot)

Fire-and-forget events go through exchange `rpg.events` (direct, durable), queue `bot.notify`,
routing key `bot.notify`. The backend declares the queue too, so events survive a bot restart
(message TTL: 1 hour).

| `event` | Payload | Result |
|---------|---------|--------|
| `session_started` | `telegram_id, session_id, lobby_name, scenario_name` | DM «Сессия началась» with buttons «Открыть в Telegram» (Web App on `/session/<id>`, logs in via initData; https only) and «Ссылка для браузера (со входом)» (callback -> fresh one-time `/auth/link?token=...&next=/session/<id>`, 5 min) |

Published from `RPGdata/app/services/bot_notify_service.py` when the master starts a session from
the lobby (the starter is not notified). Consumer: `bot/events.py`.
