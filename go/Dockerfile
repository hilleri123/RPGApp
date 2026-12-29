# Сервисы на Go. Какой собрать — docker build --target <имя>.
FROM golang:1.26-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/ ./cmd/... && mkdir /keys

FROM gcr.io/distroless/static-debian12:nonroot AS mcp
COPY --from=build /out/mcp /mcp
ENTRYPOINT ["/mcp"]

FROM gcr.io/distroless/static-debian12:nonroot AS auth
COPY --from=build /out/auth /auth
# Пустая папка с нужным владельцем: том для ключа наследует его при первом запуске.
COPY --from=build --chown=65532:65532 /keys /keys
ENTRYPOINT ["/auth"]

# Ядро на Go. Пока переезд идёт, стоит входной дверью перед ядром на Python.
FROM gcr.io/distroless/static-debian12:nonroot AS core
COPY --from=build /out/core /core
ENTRYPOINT ["/core"]

FROM gcr.io/distroless/static-debian12:nonroot AS rules
COPY --from=build /out/rules /rules
ENTRYPOINT ["/rules"]

# Ретранслятор звука для российского сервера.
FROM gcr.io/distroless/static-debian12:nonroot AS relay
COPY --from=build /out/table-relay /table-relay
ENTRYPOINT ["/table-relay"]

# Стол в Переговорке. ffmpeg превращает музыку сессии в звук комнаты.
FROM alpine:3.22 AS table
RUN apk add --no-cache ffmpeg && adduser -D -u 65532 table && mkdir /data && chown table /data
COPY --from=build /out/table /usr/local/bin/table
USER table
VOLUME /data
ENTRYPOINT ["table"]

# Итоги игры: XeLaTeX и шрифты PT ставятся до кода, чтобы правка кода не качала их заново.
FROM debian:trixie-slim AS transcript
RUN apt-get update && apt-get install -y --no-install-recommends \
    ca-certificates \
    texlive-xetex \
    texlive-latex-recommended \
    texlive-latex-extra \
    texlive-pictures \
    texlive-lang-cyrillic \
    fonts-paratype \
    && rm -rf /var/lib/apt/lists/*
COPY --from=build /out/transcript /usr/local/bin/transcript
VOLUME /data
ENTRYPOINT ["transcript"]

FROM gcr.io/distroless/static-debian12:nonroot AS assistant
COPY --from=build /out/assistant /assistant
ENTRYPOINT ["/assistant"]
