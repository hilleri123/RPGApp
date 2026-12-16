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
