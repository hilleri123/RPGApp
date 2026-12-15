# table-bridge

Бот «Стол»: входит в комнату Переговорки, пишет речь и играет музыку сессии.

## Если сервер не в России

Переговорка отвечает только российским адресам. Нужны две дороги через российский сервер:

- **вход в комнату** — HTTP-прокси, `PEREGOVORKA_PROXY_URL`;
- **звук** — ретранслятор `table-relay`, `TABLE_RELAY_URL`. HTTP-прокси UDP не носит.
  Без ретранслятора бот виден в комнате, но не слышит и не слышен. В статусе стола
  написано «в комнате, но звук не проходит».

Ретранслятор слушает только 127.0.0.1 и пускает только на публичные адреса:

```bash
docker build --target relay -t table-relay .
docker run -d --name table-relay --restart unless-stopped --network host --memory 64m \
  -e TABLE_RELAY_IP=<адрес этого сервера> -e TABLE_RELAY_PASSWORD=<пароль> table-relay
```

Прод доходит до него SSH-туннелем, рядом с прокси: `-L 172.17.0.1:3478:127.0.0.1:3478`.
В `.env` прода: `TABLE_RELAY_URL=turn:peregovorka-proxy:3478?transport=tcp` и тот же пароль.
