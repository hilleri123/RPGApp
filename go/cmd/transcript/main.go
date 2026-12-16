// transcript — итог игры: запись стола → речь → пересказ → PDF. Подробности — в internal/transcript.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"sync"
	"syscall"
	"time"

	"rpg/internal/auth"
	"rpg/internal/transcript"
)

func env(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}

func main() {
	log := slog.New(slog.NewTextHandler(os.Stdout, nil))
	if err := run(log); err != nil {
		log.Error("transcript остановился", "err", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// Адрес базы — в стандартных PGHOST, PGUSER, PGPASSWORD, PGDATABASE.
	store, err := transcript.Open(ctx, "", env("TRANSCRIPT_SCHEMA", "transcript"), env("TRANSCRIPT_DATA", "/data"))
	if err != nil {
		return err
	}
	defer store.Close()
	if media := os.Getenv("LEGACY_MEDIA"); media != "" {
		if err := store.Import(ctx, media, log); err != nil {
			return err
		}
	}

	authURL := env("AUTH_URL", "http://auth:8091")
	web := &http.Client{Timeout: time.Minute}
	core := &transcript.Core{URL: env("CORE_URL", "http://app:8000"), HTTP: web, Auth: &auth.Identity{
		URL: authURL + "/oauth/token", ID: "transcript", Secret: env("AUTH_SECRET_TRANSCRIPT", "dev-auth-transcript")}}
	hours, err := strconv.ParseFloat(env("REPORT_AI_WAIT_HOURS", "24"), 64)
	if err != nil {
		return err
	}
	builder := transcript.NewBuilder(store, core, os.Getenv("AI_HELPER") != "", time.Duration(hours*float64(time.Hour)), log)
	broker := &transcript.Broker{
		URL: env("RABBIT_URL", "amqp://rpg:rpg@rabbitmq:5672/"), Store: store,
		Handle: builder.Handle, Failed: builder.Failed, RetryAfter: time.Minute, Log: log,
	}
	keys := &auth.Verifier{URL: authURL + "/.well-known/jwks.json", HTTP: web}
	server := &http.Server{
		Addr: env("TRANSCRIPT_ADDR", ":8094"), Handler: (&transcript.Server{Store: store, Scopes: keys.Service, Log: log}).Handler(),
		// Кусок записи едет с другого сервера, и быстро это не всегда.
		ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 6 * time.Minute, IdleTimeout: 2 * time.Minute,
	}

	var loops sync.WaitGroup
	loops.Go(func() { broker.Run(ctx) })
	loops.Go(func() {
		for ctx.Err() == nil {
			if err := store.CheckWaiting(ctx, 10*time.Minute); err != nil && ctx.Err() == nil {
				log.Error("не проверить, кто заждался", "err", err)
			}
			select {
			case <-ctx.Done():
			case <-time.After(time.Minute):
			}
		}
	})
	loops.Go(func() {
		<-ctx.Done()
		closing, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = server.Shutdown(closing)
	})
	log.Info("transcript слушает", "addr", server.Addr)
	err = server.ListenAndServe()
	stop()
	loops.Wait()
	if !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
