// rules — правила игр: считает ходы Dungeon World, Gumshoe и других систем.
//
// Базы у сервиса нет, и в игру он не пишет: ядро присылает сцену и состояние хода,
// сервис отвечает, что изменить. Открыт только внутри compose.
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

	"rpg/internal/rules"
	"rpg/internal/rules/blades"
	"rpg/internal/rules/common"
	"rpg/internal/rules/dungeonworld"
	"rpg/internal/rules/gumshoe"
	"rpg/internal/rules/john"
)

func main() {
	log := slog.New(slog.NewTextHandler(os.Stdout, nil))
	addr := os.Getenv("RULES_ADDR")
	if addr == "" {
		addr = ":8095"
	}
	book := rules.NewBook([]rules.Action{common.FreeRoll{}}, append(gumshoe.Systems(), dungeonworld.System(), blades.System(), john.System())...)
	server := &http.Server{Addr: addr, Handler: book.Handler(log), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		deadline, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = server.Shutdown(deadline)
	}()
	log.Info("rules слушает", "addr", addr)
	if err := server.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		log.Error("rules остановился", "err", err)
		os.Exit(1)
	}
}
