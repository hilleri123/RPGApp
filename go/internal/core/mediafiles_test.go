package core

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestMediaServedFromVolume(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "audio"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "audio", "wind.mp3"), []byte("0123456789"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("нельзя"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(root, "leak.txt")); err != nil {
		t.Fatal(err)
	}
	s := &Server{NoPython: true, Media: &Media{Root: root}, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	h := s.Handler()
	get := func(path, rng string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if rng != "" {
			req.Header.Set("Range", rng)
		}
		h.ServeHTTP(rec, req)
		return rec
	}
	if rec := get("/api/media/audio/wind.mp3", ""); rec.Code != 200 || rec.Body.String() != "0123456789" ||
		rec.Header().Get("Content-Type") != "audio/mpeg" {
		t.Fatalf("файл: %d %q %q", rec.Code, rec.Body, rec.Header().Get("Content-Type"))
	}
	if rec := get("/media/audio/wind.mp3", "bytes=2-4"); rec.Code != http.StatusPartialContent || rec.Body.String() != "234" {
		t.Fatalf("перемотка: %d %q", rec.Code, rec.Body)
	}
	// Путь с «..», и закодированным тоже, ServeMux к ручке не пускает вовсе.
	for _, path := range []string{"/media/../" + filepath.Base(outside) + "/secret.txt",
		"/media/audio/..%2f..%2f" + filepath.Base(outside) + "%2fsecret.txt"} {
		if rec := get(path, ""); rec.Code == 200 {
			t.Fatalf("вышли из тома: %q", rec.Body)
		}
	}
	for _, path := range []string{"/media/audio", "/media/audio/", "/media/nope.png", "/media/leak.txt"} {
		if rec := get(path, ""); rec.Code != http.StatusNotFound {
			t.Fatalf("%s: ждали 404, пришло %d %q", path, rec.Code, rec.Body)
		}
	}
}
