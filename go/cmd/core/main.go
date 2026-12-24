// Ядро на Go. Пока переезд идёт, стоит входной дверью перед ядром на Python.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"rpg/internal/auth"
	"rpg/internal/core"
)

func env(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}

// cookieSecure — как у ядра на Python: явное COOKIE_SECURE важнее, иначе по окружению.
func cookieSecure() bool {
	raw := strings.TrimSpace(strings.ToLower(os.Getenv("COOKIE_SECURE")))
	if raw == "" {
		return os.Getenv("ENV") == "production"
	}
	return raw == "1" || raw == "true" || raw == "yes" || raw == "on"
}

func main() {
	log := slog.New(slog.NewTextHandler(os.Stdout, nil))
	if err := run(log); err != nil {
		log.Error("ядро остановилось", "err", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	python, err := url.Parse(env("PYTHON_URL", "http://app:8000"))
	if err != nil {
		return err
	}
	// Адрес базы — в стандартных PGHOST, PGUSER, PGPASSWORD, PGDATABASE.
	db, err := pgxpool.New(ctx, "")
	if err != nil {
		return err
	}
	defer db.Close()

	redisOpts, err := redis.ParseURL(env("REDIS_URL", "redis://redis:6379/0"))
	if err != nil {
		return err
	}
	rdb := redis.NewClient(redisOpts)
	defer rdb.Close()

	authURL := env("AUTH_URL", "http://auth:8091")
	web := &http.Client{Timeout: 10 * time.Second}
	identity := &auth.Identity{URL: authURL + "/oauth/token", ID: "core", Secret: env("AUTH_SECRET_CORE", "dev-auth-core")}
	server := &core.Server{
		DB:             db,
		Redis:          rdb,
		Keys:           &auth.Verifier{URL: authURL + "/.well-known/jwks.json", HTTP: web},
		Accounts:       &core.Accounts{URL: authURL, HTTP: web, Identity: identity},
		Yandex:         &core.Yandex{Key: os.Getenv("YANDEX_API_KEY"), Folder: os.Getenv("YANDEX_FOLDER_ID")},
		Transcript:     &core.Transcript{URL: env("TRANSCRIPT_URL", "http://transcript:8094"), HTTP: web, Identity: identity},
		SecretKey:      os.Getenv("SECRET_KEY"),
		CookieSecure:   cookieSecure(),
		TablePublicURL: strings.TrimRight(env("TABLE_PUBLIC_URL", "/table"), "/"),
		FeedbackDir:    os.Getenv("DEV_FEEDBACK_DIR"),
		Python:         python,
		PythonShell:    strings.EqualFold(os.Getenv("CORE_SESSION_SHELL"), "python"),
		NoPython:       strings.EqualFold(os.Getenv("CORE_PYTHON"), "off"),
		Rules:          &core.Rules{URL: env("RULES_URL", "http://rules:8095"), HTTP: web, Log: log},
		Media: &core.Media{Root: env("MEDIA_ROOT", "/app/media"), URLPrefix: env("MEDIA_URL_PREFIX", "/media"),
			BaseURL: env("BASE_URL", "http://localhost:6602/api")},
		Log:    log,
		Bot:    &core.Bot{URL: env("RABBIT_URL", "amqp://rpg:rpg@rabbitmq:5672/"), Log: log},
		Outbox: &core.Outbox{URL: env("RABBIT_URL", "amqp://rpg:rpg@rabbitmq:5672/"), Log: log},
	}
	go server.Run(ctx)
	front := &http.Server{
		Addr: env("CORE_ADDR", ":8000"), Handler: server.Handler(),
		// Сокет стола и выгрузки живут долго: общего срока на ответ нет.
		ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute,
	}
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = front.Shutdown(shutdown)
	}()
	log.Info("ядро слушает", "addr", front.Addr, "python", python.String())
	if err := front.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
