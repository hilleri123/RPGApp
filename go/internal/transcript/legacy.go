package transcript

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/jackc/pgx/v5"
)

// Import забирает записи и итоги, которые до появления сервиса лежали в таблицах и папке
// ядра. Выполняется один раз, до начала работы. Когда все серверы перейдут, файл и старые
// таблицы удаляются.
//
// Файлы переносятся, а не копируются: общая папка ядра открыта в сеть без входа.
func (s *Store) Import(ctx context.Context, media string, log *slog.Logger) error {
	var old, known bool
	if err := s.db.QueryRow(ctx, `
		SELECT to_regclass('public.table_session') IS NOT NULL AND to_regclass('public.game_report') IS NOT NULL,
			EXISTS (SELECT 1 FROM game)`).Scan(&old, &known); err != nil {
		return err
	}
	if !old {
		return nil
	}
	if !known {
		if err := s.importRows(ctx, media, log); err != nil {
			return err
		}
	}
	return s.dropCopied(media)
}

func (s *Store) importRows(ctx context.Context, media string, log *slog.Logger) error {
	type file struct{ ID, Path string }
	rows, _ := s.db.Query(ctx, `
		SELECT s.id::text, s.file_path FROM public.table_segment s JOIN public.table_session t ON t.id = s.table_session_id
		WHERE t.status <> 'discarded'`)
	segments, err := pgx.CollectRows(rows, pgx.RowToStructByPos[file])
	if err != nil {
		return err
	}
	rows, _ = s.db.Query(ctx, `SELECT game_session_id::text, file_path FROM public.game_report WHERE file_path IS NOT NULL`)
	reports, err := pgx.CollectRows(rows, pgx.RowToStructByPos[file])
	if err != nil {
		return err
	}
	ids, sizes := []string{}, []int64{}
	for _, f := range segments {
		size, err := copyFile(filepath.Join(media, filepath.Clean("/"+f.Path)), s.segmentPath(f.ID))
		if errors.Is(err, os.ErrNotExist) {
			log.Warn("файла записи нет", "segment", f.ID)
		} else if err != nil {
			return err
		}
		ids, sizes = append(ids, f.ID), append(sizes, size)
	}
	built := []string{}
	for _, f := range reports {
		if _, err := copyFile(filepath.Join(media, filepath.Clean("/"+f.Path)), s.reportPath(f.ID)); err == nil {
			built = append(built, f.ID)
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	err = pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		for _, q := range []struct {
			sql  string
			args []any
		}{
			{sql: `INSERT INTO game (session_id, erased)
				SELECT game_session_id, bool_or(status = 'discarded') FROM public.table_session GROUP BY 1`},
			{sql: `INSERT INTO game (session_id, status, error, skip_ai, requested_at, checked_at, recap, recap_attempts,
					file_name, built_at, sent_at)
				SELECT r.game_session_id, CASE r.status WHEN 'building' THEN 'waiting' WHEN 'recap' THEN 'waiting' ELSE r.status END,
					coalesce(r.error, ''), r.skip_ai, r.requested_at, '-infinity', r.recap, r.recap_attempts,
					CASE WHEN r.game_session_id = ANY($1::uuid[]) THEN
						left(regexp_replace(coalesce(nullif(g.name, ''), 'игра'), '[^[:alnum:]_. -]+', '', 'g'), 60)
						|| ' ' || to_char(g.created_at AT TIME ZONE 'Europe/Moscow', 'DD.MM.YYYY') || '.pdf' ELSE '' END,
					r.built_at, r.sent_at
				FROM public.game_report r JOIN public.game_session g ON g.id = r.game_session_id
				ON CONFLICT (session_id) DO UPDATE SET status = excluded.status, error = excluded.error, skip_ai = excluded.skip_ai,
					requested_at = excluded.requested_at, checked_at = excluded.checked_at, recap = excluded.recap,
					recap_attempts = excluded.recap_attempts, file_name = excluded.file_name, built_at = excluded.built_at,
					sent_at = excluded.sent_at
				WHERE NOT game.erased`, args: []any{built}},
			{sql: `INSERT INTO run (id, session_id, room_url, status, detail, created_at, joined_at, left_at)
				SELECT id, game_session_id, room_url, CASE status WHEN 'transcribing' THEN 'ready' ELSE status END,
					coalesce(status_detail, ''), created_at, joined_at, left_at
				FROM public.table_session WHERE status <> 'discarded'`},
			{sql: `INSERT INTO participant (id, run_id, jitsi_id, display_name, bind)
				SELECT p.id, p.table_session_id, p.jitsi_id, p.display_name, CASE
					WHEN p.bind_kind = 'master' THEN 'master'
					WHEN p.bind_kind = 'observer' AND p.observer_code <> '' THEN 'observer:' || p.observer_code
					WHEN p.character_id IS NOT NULL THEN 'character:' || p.character_id ELSE '' END
				FROM public.table_participant p JOIN run ON run.id = p.table_session_id`},
			{sql: `INSERT INTO segment (id, run_id, participant_id, started_at, ended_at, bytes, status, error, claimed_at, attempts)
				SELECT s.id, s.table_session_id, s.participant_id, s.real_started_at, s.real_ended_at, f.size,
					CASE WHEN f.size = 0 AND s.status IN ('pending', 'transcribing') THEN 'error' ELSE s.status END,
					CASE WHEN f.size = 0 THEN 'Файла записи нет' ELSE coalesce(s.error, '') END, s.claimed_at, s.attempts
				FROM public.table_segment s JOIN unnest($1::uuid[], $2::bigint[]) AS f (id, size) ON f.id = s.id`,
				args: []any{ids, sizes}},
			{sql: `INSERT INTO utterance (id, segment_id, text, confidence, started_at, ended_at)
				SELECT u.id, u.segment_id, u.text, u.confidence, u.real_started_at, u.real_ended_at
				FROM public.table_utterance u JOIN segment ON segment.id = u.segment_id`},
			{sql: `INSERT INTO music (id, run_id, path, started_at, ended_at, position_start, position_end)
				SELECT m.id, m.table_session_id, m.path, m.started_at, m.ended_at, m.position_start, m.position_end
				FROM public.table_music_span m JOIN run ON run.id = m.table_session_id`},
		} {
			if _, err := tx.Exec(ctx, q.sql, q.args...); err != nil {
				return err
			}
		}
		return nil
	})
	if err == nil {
		log.Info("записи перенесены из таблиц ядра", "segments", len(ids), "reports", len(built))
	}
	return err
}

func copyFile(from, to string) (int64, error) {
	source, err := os.Open(from)
	if err != nil {
		return 0, err
	}
	defer source.Close()
	target, err := os.Create(to)
	if err != nil {
		return 0, err
	}
	size, err := io.Copy(target, source)
	return size, errors.Join(err, target.Sync(), target.Close())
}

// dropCopied стирает в папке ядра то, чья полная копия уже есть здесь.
func (s *Store) dropCopied(media string) error {
	for from, to := range map[string]string{"table/segments": "segments", "reports": "reports"} {
		files, err := os.ReadDir(filepath.Join(media, from))
		if errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return err
		}
		for _, f := range files {
			old := filepath.Join(media, from, f.Name())
			was, err := os.Stat(old)
			if err != nil {
				return err
			}
			if now, err := os.Stat(filepath.Join(s.dir, to, f.Name())); err == nil && now.Size() == was.Size() {
				if err := os.Remove(old); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
