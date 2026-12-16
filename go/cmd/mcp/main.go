// mcp — инструменты для ИИ поверх внешнего API мастера.
//
// Своей базы и своих прав у сервиса нет: каждый запрос идёт в /api/v1 с тем токеном,
// с которым пришёл ИИ, и всё, чего не разрешает токен, отклоняет сам API.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

func env(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}

func main() {
	log := slog.New(slog.NewTextHandler(os.Stdout, nil))
	server := &http.Server{
		Addr:              env("MCP_ADDR", ":8090"),
		Handler:           handler(env("MASTER_API_URL", "http://app:8000/v1"), log),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		deadline, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = server.Shutdown(deadline)
	}()
	log.Info("mcp слушает", "addr", server.Addr)
	if err := server.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		log.Error("mcp остановился", "err", err)
		os.Exit(1)
	}
}
