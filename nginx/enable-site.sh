#!/usr/bin/env bash
# Включить сайт на новом домене: сертификат Let's Encrypt и конфиг nginx.
# Запускать на сервере от root: bash nginx/enable-site.sh
# Повторный запуск безопасен. Конфиги других сайтов не трогает.
set -euo pipefail

DOMAIN="${1:-testapp-shurik.dev}"
SOURCE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/sites-enabled/$DOMAIN"
TARGET="/etc/nginx/sites-available/$DOMAIN"
LINK="/etc/nginx/sites-enabled/$DOMAIN"
WEBROOT=/var/www/letsencrypt

die() { echo "ОШИБКА: $*" >&2; exit 1; }

[[ $EUID -eq 0 ]] || die "нужен root"
[[ -f $SOURCE ]] || die "нет конфига $SOURCE"
command -v certbot >/dev/null || die "нет certbot"

reload() {
  if ! nginx -t; then
    rm -f "$LINK"
    die "nginx не принял конфиг, новый сайт выключен, старый работает как раньше"
  fi
  nginx -s reload
  sleep 1
}

mkdir -p "$WEBROOT"
if [[ ! -f /etc/letsencrypt/live/$DOMAIN/fullchain.pem ]]; then
  echo "==> Сайт по http, чтобы Let's Encrypt проверил домен"
  cat > "$TARGET" <<CONF
server {
    listen 80;
    listen [::]:80;
    server_name $DOMAIN;
    location /.well-known/acme-challenge/ { root $WEBROOT; }
}
CONF
  ln -sfn "$TARGET" "$LINK"
  reload
  echo "==> Сертификат"
  certbot certonly --webroot -w "$WEBROOT" -d "$DOMAIN" --non-interactive --deploy-hook "nginx -s reload" \
    || die "сертификат не выдан: проверьте, что DNS домена уже смотрит на этот сервер, и запустите ещё раз"
fi

echo "==> Полный конфиг"
install -m 644 "$SOURCE" "$TARGET"
ln -sfn "$TARGET" "$LINK"
reload
echo "==> Готово: https://$DOMAIN"
