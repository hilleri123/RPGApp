package spool

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func enqueue(t *testing.T, s *Spool, body string) string {
	t.Helper()
	path, err := s.NewFile()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	meta := Meta{TableID: "t1", JitsiID: "room/alice", Name: "alice", Started: time.Now(), Ended: time.Now()}
	if err := s.Enqueue(path, meta); err != nil {
		t.Fatal(err)
	}
	return path
}

func files(t *testing.T, dir string) []string {
	t.Helper()
	all, _ := filepath.Glob(filepath.Join(dir, "*"))
	return all
}

func TestFlushSendsAndRemoves(t *testing.T) {
	dir := t.TempDir()
	var sent []string
	s, _ := New(dir, func(meta Meta, path string) error {
		raw, _ := os.ReadFile(path)
		sent = append(sent, meta.Name+":"+string(raw))
		return nil
	})
	enqueue(t, s, "one")
	enqueue(t, s, "two")
	if failed := s.Flush(); failed {
		t.Fatal("unexpected failure")
	}
	if len(sent) != 2 || sent[0] != "alice:one" || sent[1] != "alice:two" {
		t.Fatalf("sent %v", sent)
	}
	if left := files(t, dir); len(left) != 0 {
		t.Fatalf("left %v", left)
	}
}

func TestFlushKeepsChunkOnRetryableError(t *testing.T) {
	dir := t.TempDir()
	fail := true
	sends := 0
	s, _ := New(dir, func(Meta, string) error {
		sends++
		if fail {
			return errors.New("connection refused")
		}
		return nil
	})
	enqueue(t, s, "one")
	if failed := s.Flush(); !failed {
		t.Fatal("must report failure")
	}
	if left := files(t, dir); len(left) != 2 {
		t.Fatalf("chunk must stay for retry, left %v", left)
	}
	fail = false
	if failed := s.Flush(); failed || sends != 2 {
		t.Fatalf("retry: failed=%v sends=%d", failed, sends)
	}
	if left := files(t, dir); len(left) != 0 {
		t.Fatalf("left %v", left)
	}
}

func TestFlushDropsPermanentlyRefused(t *testing.T) {
	dir := t.TempDir()
	s, _ := New(dir, func(Meta, string) error { return Permanent(errors.New("404 table gone")) })
	enqueue(t, s, "one")
	if failed := s.Flush(); failed {
		t.Fatal("permanent refusal is not a retry")
	}
	if left := files(t, dir); len(left) != 0 {
		t.Fatalf("left %v", left)
	}
}

func TestUnfinishedRecordingIsNotSent(t *testing.T) {
	dir := t.TempDir()
	sends := 0
	s, _ := New(dir, func(Meta, string) error { sends++; return nil })
	if _, err := s.NewFile(); err != nil {
		t.Fatal(err)
	}
	s.Flush()
	if sends != 0 {
		t.Fatal("a .part file must wait for Enqueue")
	}
}
