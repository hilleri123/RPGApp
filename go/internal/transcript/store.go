// Package transcript — итог игры: запись стола → речь → пересказ → PDF.
//
// Запись сдаёт сервис стола, речь и пересказ считает помощник на домашней машине, ход
// игры без речи отдаёт ядро. Шаги идут событиями через RabbitMQ: событие пишется в базу
// вместе с самим изменением, поэтому остановка любой стороны ничего не теряет.
package transcript

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed schema.sql
var schemaSQL string

var (
	// ErrGone: игру прервали или удалили, её записи не нужны.
	ErrGone     = errors.New("запись больше не нужна")
	ErrNotFound = errors.New("не найдено")
	// ErrStale: эту работу уже сдали, вернули в очередь или удалили.
	ErrStale = errors.New("эту работу уже не ждут")
)

// Store — таблицы в своей схеме и файлы в своей папке.
type Store struct {
	db  *pgxpool.Pool
	dir string
	// wake будит отправку событий: ждать следующей проверки незачем.
	wake chan struct{}
}

var schemaName = regexp.MustCompile(`^[a-z_]+$`)

// Open подключается к базе и создаёт таблицы. Пустой dsn — адрес из PGHOST, PGUSER и остальных.
func Open(ctx context.Context, dsn, schema, dir string) (*Store, error) {
	if !schemaName.MatchString(schema) {
		return nil, fmt.Errorf("плохое имя схемы: %q", schema)
	}
	for _, name := range []string{"segments", "reports"} {
		if err := os.MkdirAll(filepath.Join(dir, name), 0o755); err != nil {
			return nil, err
		}
	}
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, err
	}
	config.MaxConns = 5
	config.ConnConfig.RuntimeParams["search_path"] = schema
	db, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		return nil, err
	}
	for _, sql := range []string{"CREATE SCHEMA IF NOT EXISTS " + schema, schemaSQL} {
		if _, err := db.Exec(ctx, sql); err != nil {
			db.Close()
			return nil, err
		}
	}
	return &Store{db: db, dir: dir, wake: make(chan struct{}, 1)}, nil
}

func (s *Store) Close() { s.db.Close() }

func (s *Store) segmentPath(id string) string { return filepath.Join(s.dir, "segments", id+".ogg") }
func (s *Store) reportPath(session string) string {
	return filepath.Join(s.dir, "reports", session+".pdf")
}

// tx выполняет do одной транзакцией и будит отправку событий.
func (s *Store) tx(ctx context.Context, do func(pgx.Tx) error) error {
	if err := pgx.BeginFunc(ctx, s.db, do); err != nil {
		return err
	}
	select {
	case s.wake <- struct{}{}:
	default:
	}
	return nil
}

// Event — шаг сборки. Порядок и повторы не важны: сервис каждый раз смотрит в базу,
// чего игре не хватает.
type Event struct {
	Event     string `json:"event"`
	SessionID string `json:"session_id"`
}

const (
	SessionFinished    = "session.finished"    // ядро: игра кончилась, нужны итоги
	SessionInterrupted = "session.interrupted" // ядро: игру прервали, записи не нужны
	SessionDeleted     = "session.deleted"     // ядро: игру удалили
	ReportRequested    = "report.requested"    // мастер заказал итоги заново
	RecordingReady     = "recording.ready"     // запись доехала целиком
	SpeechReady        = "speech.ready"        // вся речь распознана
	RecapReady         = "recap.ready"         // пересказ готов, или его уже не будет
	ReportCheck        = "report.check"        // итоги давно ждут: не вышел ли срок
	ReportReady        = "report.ready"        // PDF собран, бот может рассылать
)

// emit ставит событие в очередь на отправку вместе с изменением, о котором оно говорит.
func emit(ctx context.Context, tx pgx.Tx, queue string, body any) error {
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO outbox (queue, body) VALUES ($1, $2)`, queue, raw)
	return err
}

func step(ctx context.Context, tx pgx.Tx, event, session string) error {
	return emit(ctx, tx, EventsQueue, Event{event, session})
}

// heard: распознавать в игре больше нечего.
const heard = `NOT EXISTS (
	SELECT 1 FROM run r WHERE r.session_id = game.session_id AND (r.status NOT IN ('ready', 'error') OR r.waiting > 0
		OR EXISTS (SELECT 1 FROM segment s WHERE s.run_id = r.id AND s.status IN ('pending', 'transcribing'))))`

// erase стирает записи и итоги игры. Сначала файлы: если не выйдет, событие придёт снова.
func (s *Store) erase(ctx context.Context, session string) error {
	// Метка раньше файлов: после неё новых кусков уже не принимают.
	if _, err := s.db.Exec(ctx, `
		INSERT INTO game (session_id, erased) VALUES ($1, true)
		ON CONFLICT (session_id) DO UPDATE SET erased = true, status = '', error = '', course = NULL,
			recap = NULL, recap_source = '', build = NULL, file_name = ''`, session); err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		// Заходы заперты до конца: кусок, который сохраняют прямо сейчас, дождётся и не найдёт своего захода.
		rows, _ := tx.Query(ctx, `SELECT id::text FROM run WHERE session_id = $1 FOR UPDATE`, session)
		runs, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		rows, _ = tx.Query(ctx, `SELECT id::text FROM segment WHERE run_id = ANY($1::uuid[])`, runs)
		segments, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		paths := []string{s.reportPath(session)}
		for _, id := range segments {
			paths = append(paths, s.segmentPath(id))
		}
		for _, path := range paths {
			if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		_, err = tx.Exec(ctx, `DELETE FROM run WHERE session_id = $1`, session)
		return err
	})
}
