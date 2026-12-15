# Помощник: распознавание речи и пересказ игр

Сервер записывает стол и хранит результат, а считает эта программа на домашней
машине. Она сама подключается к серверу: открывать порты не нужно.

- **Речь** — GigaAM-v3 (449 МБ), на видеокарте.
- **Пересказ** — GigaChat 3.1 Lightning (6,5 ГБ) через ollama.

Обе модели открытые, в облако Сбера ничего не уходит.

## Установка

Нужны Python 3.10+, ffmpeg и [ollama](https://ollama.com). Видеокарта NVIDIA
желательна: без неё всё работает, но медленно.

```bash
ollama pull hf.co/ai-sage/GigaChat3.1-10B-A1.8B-GGUF:Q4_K_M
cp .env.example .env      # впишите AI_WORKER_TOKEN, тот же, что в .env сервера
./run.sh --once           # в первый раз поставит зависимости
```

## Запуск

```bash
./run.sh          # работать, пока не остановят (Ctrl+C)
./run.sh --once   # разобрать накопившееся и выйти
```

Машину можно выключать: работа ждёт на сервере. Если помощник не появился за сутки
(`REPORT_AI_WAIT_HOURS` в `.env` сервера), PDF соберётся без недостающего. Мастер
может не ждать и нажать «Собрать сейчас».

Прерванная работа вернётся в очередь: сразу, если помощника остановили, или через
20–30 минут, если он упал. После трёх неудач сервер больше её не предлагает.

## Автозапуск

`~/.config/systemd/user/rpg-helper.service`:

```ini
[Unit]
Description=RPG: распознавание и пересказ

[Service]
ExecStart=%h/Work/rpg/RPGApp/ai-helper/run.sh
Restart=on-failure
RestartSec=60

[Install]
WantedBy=default.target
```

```bash
systemctl --user enable --now rpg-helper
journalctl --user -fu rpg-helper
```

## Тесты

```bash
.venv/bin/pip install pytest && .venv/bin/python -m pytest -q
```
