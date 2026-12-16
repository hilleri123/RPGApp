# Сервисы на Go. Какой собрать — docker build --target <имя>.
FROM golang:1.25-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/ ./cmd/...

FROM gcr.io/distroless/static-debian12:nonroot AS mcp
COPY --from=build /out/mcp /mcp
ENTRYPOINT ["/mcp"]
