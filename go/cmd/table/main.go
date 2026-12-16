// table — стол в Переговорке: бот в комнате, музыка сессии, запись речи. Подробности — в internal/table/room.
package main

import (
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"rpg/internal/auth"
	"rpg/internal/table/api"
	"rpg/internal/table/media"
	"rpg/internal/table/room"
)

type clockWriter struct{ dst io.Writer }

// Строка лога целиком уходит одной записью: иначе время и текст соседних строк перемешаются.
func (w clockWriter) Write(p []byte) (int, error) {
	_, err := w.dst.Write(append([]byte(time.Now().In(room.Clock).Format("02.01.2006 15:04:05-07 ")), p...))
	return len(p), err
}

func env(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}

func main() {
	log.SetFlags(0)
	log.SetOutput(clockWriter{os.Stderr})
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	data := env("TABLE_DATA", "/data")
	store, err := room.OpenStore(data)
	if err != nil {
		return err
	}
	defer store.Close()
	if err := store.Recover(); err != nil {
		return err
	}
	core := api.New(env("CORE_URL", "http://app:8000"), env("TRANSCRIPT_URL", "http://transcript:8094"),
		env("TABLE_BRIDGE_TOKEN", "dev-table-bridge"))
	desk := room.NewDesk(store, core, &media.Library{Dir: filepath.Join(data, "music"), Limit: 500 << 20, Fetch: core.Track})
	keys := &auth.Verifier{URL: core.Base + "/auth/keys", HTTP: &http.Client{Timeout: 10 * time.Second}}
	server := &http.Server{
		Addr:              env("TABLE_ADDR", ":8092"),
		Handler:           (&room.Server{Desk: desk, Ticket: keys.Ticket, Origin: os.Getenv("SITE_URL")}).Handler(),
		ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second, IdleTimeout: 2 * time.Minute,
	}
	served := make(chan error, 1)
	go func() { served <- server.ListenAndServe() }()
	go func() {
		if err := <-served; !errors.Is(err, http.ErrServerClosed) {
			log.Printf("порт: %v", err)
			stop()
		}
	}()
	log.Printf("стол слушает %s, ядро у %s, запись сдаю в %s", server.Addr, core.Base, core.Records)
	desk.Run(ctx) // возвращается, когда боты вышли и файлы дописаны
	closing, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return server.Shutdown(closing)
}
