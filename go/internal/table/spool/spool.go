// Package spool keeps recorded chunks on disk until the server has them.
//
// A chunk is two files: <name>.ogg with the sound and <name>.json with who and when.
// The .json appears last, so a chunk without it is still being written. Nothing is read
// into memory: the sender streams the file, and the files go away only after a 2xx.
// Chunks left over after a restart are sent on the next pass.
package spool

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

type Meta struct {
	TableID string    `json:"table_id"`
	JitsiID string    `json:"jitsi_id"`
	Name    string    `json:"display_name"`
	Started time.Time `json:"started"`
	Ended   time.Time `json:"ended"`
}

// Sender uploads one chunk. Return Permanent(err) when retrying will not help.
type Sender func(meta Meta, path string) error

type permanent struct{ error }

func (p permanent) Unwrap() error { return p.error }

// Permanent marks an error that retrying will not fix (the table is gone, the file is refused).
func Permanent(err error) error { return permanent{err} }

func IsPermanent(err error) bool {
	var p permanent
	return errors.As(err, &p)
}

const partSuffix = ".ogg.part"

type Spool struct {
	Dir     string
	send    Sender
	wake    chan struct{}
	idle    time.Duration
	backoff time.Duration
}

func DefaultDir() string {
	root := os.Getenv("MEDIA_ROOT")
	if root == "" {
		root = "/app/media"
	}
	return filepath.Join(root, "table", "spool")
}

func New(dir string, send Sender) (*Spool, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	return &Spool{Dir: dir, send: send, wake: make(chan struct{}, 1), idle: 5 * time.Second}, nil
}

// NewFile returns a path to record a chunk into. It is not sent until Enqueue.
func (s *Spool) NewFile() (string, error) {
	// Chunks are sent in name order, so the name must tell apart two made in the same second.
	file, err := os.CreateTemp(s.Dir, time.Now().UTC().Format("20060102T150405.000000000")+"-*"+partSuffix)
	if err != nil {
		return "", err
	}
	path := file.Name()
	return path, file.Close()
}

// Enqueue hands a finished recording to the sender. The spool owns the file afterwards.
func (s *Spool) Enqueue(path string, meta Meta) error {
	final := strings.TrimSuffix(path, ".part")
	if final == path {
		final = path + ".ogg"
	}
	if err := os.Rename(path, final); err != nil {
		return err
	}
	raw, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	metaPath := strings.TrimSuffix(final, ".ogg") + ".json"
	if err := os.WriteFile(metaPath+".tmp", raw, 0o644); err != nil {
		return err
	}
	if err := os.Rename(metaPath+".tmp", metaPath); err != nil {
		return err
	}
	select {
	case s.wake <- struct{}{}:
	default:
	}
	return nil
}

// Run sends chunks until ctx ends. Failed sends are retried with a growing pause.
func (s *Spool) Run(ctx context.Context) {
	s.dropStaleParts(6 * time.Hour)
	for {
		wait := s.idle
		if failed := s.Flush(); failed {
			if s.backoff == 0 {
				s.backoff = 5 * time.Second
			} else if s.backoff < time.Minute {
				s.backoff *= 2
			}
			wait = s.backoff
		} else {
			s.backoff = 0
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-s.wake:
			timer.Stop()
		case <-timer.C:
		}
	}
}

// Flush sends everything that is ready, oldest first. It stops at the first retryable failure.
func (s *Spool) Flush() (failed bool) {
	metas, _ := filepath.Glob(filepath.Join(s.Dir, "*.json"))
	sort.Strings(metas)
	for _, metaPath := range metas {
		audio := strings.TrimSuffix(metaPath, ".json") + ".ogg"
		raw, err := os.ReadFile(metaPath)
		var meta Meta
		if err == nil {
			err = json.Unmarshal(raw, &meta)
		}
		if err != nil {
			log.Printf("очередь записей: %s испорчен, убираю: %v", filepath.Base(metaPath), err)
			s.remove(metaPath, audio)
			continue
		}
		if _, err := os.Stat(audio); err != nil {
			s.remove(metaPath)
			continue
		}
		if err := s.send(meta, audio); err != nil {
			if IsPermanent(err) {
				log.Printf("кусок записи не принят, убираю: %v", err)
				s.remove(metaPath, audio)
				continue
			}
			log.Printf("кусок записи не ушёл, повторю: %v", err)
			return true
		}
		s.remove(metaPath, audio)
	}
	return false
}

func (s *Spool) remove(paths ...string) {
	for _, path := range paths {
		_ = os.Remove(path)
	}
}

// A .part file older than this belongs to a recording that died with the process.
func (s *Spool) dropStaleParts(age time.Duration) {
	parts, _ := filepath.Glob(filepath.Join(s.Dir, "*"+partSuffix))
	for _, part := range parts {
		if info, err := os.Stat(part); err == nil && time.Since(info.ModTime()) > age {
			_ = os.Remove(part)
		}
	}
}
