package api

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func signed(token string) *Auth {
	return &Auth{token: token, until: time.Now().Add(time.Hour)}
}

func TestUploadSegmentStreamsFile(t *testing.T) {
	body := bytes.Repeat([]byte("opus"), 3<<20) // 12 MB
	path := filepath.Join(t.TempDir(), "chunk.ogg")
	if err := os.WriteFile(path, body, 0o644); err != nil {
		t.Fatal(err)
	}
	var got []byte
	var jitsi string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" || r.URL.Path != "/internal/tables/t1/segments" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		jitsi = r.FormValue("jitsi_id")
		file, _, err := r.FormFile("file")
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		got, _ = io.ReadAll(file)
	}))
	defer server.Close()
	client := Client{Base: server.URL, Auth: signed("tok"), HTTP: server.Client()}
	if err := client.UploadSegment("t1", "room/alice", "alice", time.Now(), time.Now(), path); err != nil {
		t.Fatal(err)
	}
	if jitsi != "room/alice" || !bytes.Equal(got, body) {
		t.Fatalf("server got jitsi=%q and %d bytes", jitsi, len(got))
	}
}

func TestUploadSegmentReportsStatus(t *testing.T) {
	path := filepath.Join(t.TempDir(), "chunk.ogg")
	_ = os.WriteFile(path, []byte("x"), 0o644)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		http.Error(w, "gone", http.StatusNotFound)
	}))
	defer server.Close()
	client := Client{Base: server.URL, Auth: signed("tok"), HTTP: server.Client()}
	err := client.UploadSegment("t1", "j", "n", time.Now(), time.Now(), path)
	var refused *HTTPError
	if !errors.As(err, &refused) || refused.Status != http.StatusNotFound {
		t.Fatalf("want 404 HTTPError, got %v", err)
	}
}
