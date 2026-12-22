package core

import (
	"context"
	"io"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

// testRedis — Redis из compose.dev.yml (порт 6606), своя база. Нет его — тест пропускается.
func testRedis(t *testing.T) *redis.Client {
	t.Helper()
	addr := os.Getenv("TEST_REDIS_ADDR")
	if addr == "" {
		addr = "127.0.0.1:6606"
	}
	rdb := redis.NewClient(&redis.Options{Addr: addr, DB: 15})
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := rdb.Ping(ctx).Err(); err != nil {
		t.Skipf("Redis недоступен: %v", err)
	}
	t.Cleanup(func() { rdb.Close() })
	return rdb
}

func TestTableLockIsSharedAndWaits(t *testing.T) {
	rdb := testRedis(t)
	s := &Server{Redis: rdb, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	ctx := context.Background()
	key := "lock:launched:test-" + time.Now().Format("150405.000000")
	t.Cleanup(func() { rdb.Del(context.Background(), key) })

	// Так держит стол ядро на Python: SET NX PX со своим токеном.
	if ok, _ := rdb.SetNX(ctx, key, "python", time.Second).Result(); !ok {
		t.Fatal("блокировку не взять")
	}
	go func() {
		time.Sleep(150 * time.Millisecond)
		releaseIfMine.Run(ctx, rdb, []string{key}, "python")
	}()
	start := time.Now()
	if err := s.lock(ctx, key, "go"); err != nil {
		t.Fatal(err)
	}
	if waited := time.Since(start); waited < 100*time.Millisecond {
		t.Fatalf("Go не дождался Python: %v", waited)
	}
	if owner, _ := rdb.Get(ctx, key).Result(); owner != "go" {
		t.Fatalf("стол держит %q", owner)
	}
	// Чужую блокировку не снимаем.
	releaseIfMine.Run(ctx, rdb, []string{key}, "python")
	if owner, _ := rdb.Get(ctx, key).Result(); owner != "go" {
		t.Fatal("сняли чужую блокировку")
	}
}
