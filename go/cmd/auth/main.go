// auth — общий вход для людей и сервисов. Подробности — в internal/auth.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"rpg/internal/auth"
)

func env(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}

// clients — кто бывает и что кому можно. Секреты приходят из окружения.
func clients(production bool, log *slog.Logger) map[string]auth.Client {
	out := map[string]auth.Client{}
	for _, c := range []struct {
		name, secret string
		scopes       []string
	}{
		{"core", "AUTH_SECRET_CORE", []string{"accounts", "transcript"}},
		{"telegram-bot", "AUTH_SECRET_BOT", []string{"links", "lobbies", "reports"}},
		{"transcript", "AUTH_SECRET_TRANSCRIPT", []string{"games"}},
		{"table-bridge", "TABLE_BRIDGE_TOKEN", []string{"table"}},
		{"ai-helper", "AI_WORKER_TOKEN", []string{"ai-jobs"}},
	} {
		secret := os.Getenv(c.secret)
		if production && strings.HasPrefix(secret, "dev-") {
			log.Error("секрет для разработки на боевом сервере не принимается", "client", c.name)
			secret = ""
		}
		if secret == "" {
			log.Warn("сервис без секрета, токенов ему не будет", "client", c.name)
			continue
		}
		out[c.name] = auth.Client{Secret: secret, Scopes: c.scopes}
	}
	return out
}

func main() {
	log := slog.New(slog.NewTextHandler(os.Stdout, nil))
	if err := run(log); err != nil {
		log.Error("auth остановился", "err", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	signer, err := auth.LoadSigner(env("AUTH_KEY_FILE", "/keys/auth.pem"))
	if err != nil {
		return err
	}
	// Адрес базы — в стандартных PGHOST, PGUSER, PGPASSWORD, PGDATABASE.
	store, err := auth.OpenStore(ctx, "", env("AUTH_SCHEMA", "auth"))
	if err != nil {
		return err
	}
	defer store.Close()

	service := &auth.Server{
		Store: store, Signer: signer, Log: log, Now: time.Now, BotToken: os.Getenv("BOT_TOKEN"),
		Clients: clients(env("ENV", "production") == "production", log),
	}
	server := &http.Server{
		Addr: env("AUTH_ADDR", ":8091"), Handler: service.Handler(),
		ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second, IdleTimeout: 2 * time.Minute,
	}
	go func() {
		<-ctx.Done()
		deadline, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = server.Shutdown(deadline)
	}()
	log.Info("auth слушает", "addr", server.Addr)
	if err := server.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
