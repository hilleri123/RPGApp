package transcript

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Run — заход бота, как его присылает сервис стола и читает ядро.
type Run struct {
	ID           string        `json:"id"`
	Label        string        `json:"label,omitempty"` // session:<id>
	RoomURL      string        `json:"room_url"`
	Status       string        `json:"status"`
	Detail       string        `json:"detail"`
	Created      time.Time     `json:"created_at"`
	Joined       *time.Time    `json:"joined_at"`
	Left         *time.Time    `json:"left_at"`
	Waiting      int           `json:"segments_waiting"`
	Participants []Participant `json:"participants"`
	Music        []Music       `json:"music"`
	Segments     []Segment     `json:"segments"`
	Utterances   []Utterance   `json:"utterances"`
}

type Participant struct {
	ID    string `json:"id"`
	Jitsi string `json:"jitsi_id"`
	Name  string `json:"display_name"`
	Bind  string `json:"bind"`
	RunID string `json:"-"`
}

type Music struct {
	ID      string    `json:"id"`
	Path    string    `json:"path"`
	Started time.Time `json:"started_at"`
	Ended   time.Time `json:"ended_at"`
	From    float64   `json:"position_start"`
	To      float64   `json:"position_end"`
	RunID   string    `json:"-"`
}

type Segment struct {
	ID            string    `json:"id"`
	ParticipantID string    `json:"participant_id"`
	Started       time.Time `json:"started_at"`
	Ended         time.Time `json:"ended_at"`
	Bytes         int64     `json:"bytes"`
	Status        string    `json:"status"`
	RunID         string    `json:"-"`
}

type Utterance struct {
	ID            string    `json:"id"`
	ParticipantID string    `json:"participant_id"`
	Text          string    `json:"text"`
	Confidence    *float64  `json:"confidence"`
	Started       time.Time `json:"started_at"`
	Ended         time.Time `json:"ended_at"`
	RunID         string    `json:"-"`
}

// PutRun сохраняет копию захода. Повтор безвреден: всё сверяется по id.
func (s *Store) PutRun(ctx context.Context, run Run) error {
	session := strings.TrimPrefix(run.Label, "session:")
	return s.tx(ctx, func(tx pgx.Tx) error {
		var erased bool
		if err := tx.QueryRow(ctx, `
			INSERT INTO game (session_id) VALUES ($1)
			ON CONFLICT (session_id) DO UPDATE SET session_id = excluded.session_id
			RETURNING erased`, session).Scan(&erased); err != nil {
			return err
		}
		if erased {
			return ErrGone
		}
		const closed = `(status IN ('ready', 'error') AND waiting = 0)`
		var before bool
		if err := tx.QueryRow(ctx, `SELECT `+closed+` FROM run WHERE id = $1`, run.ID).Scan(&before); err != nil &&
			!errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		var after bool
		if err := tx.QueryRow(ctx, `
			INSERT INTO run (id, session_id, room_url, status, detail, created_at, joined_at, left_at, waiting)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
			ON CONFLICT (id) DO UPDATE SET room_url = excluded.room_url, status = excluded.status,
				detail = excluded.detail, joined_at = excluded.joined_at, left_at = excluded.left_at, waiting = excluded.waiting
			RETURNING `+closed, run.ID, session, run.RoomURL, run.Status, run.Detail, run.Created,
			run.Joined, run.Left, run.Waiting).Scan(&after); err != nil {
			return err
		}
		known := make([]string, 0, len(run.Participants))
		for _, p := range run.Participants {
			known = append(known, p.ID)
			if _, err := tx.Exec(ctx, `
				INSERT INTO participant (id, run_id, jitsi_id, display_name, bind) VALUES ($1, $2, $3, $4, $5)
				ON CONFLICT (id) DO UPDATE SET jitsi_id = excluded.jitsi_id, display_name = excluded.display_name,
					bind = excluded.bind`, p.ID, run.ID, p.Jitsi, p.Name, p.Bind); err != nil {
				return err
			}
		}
		// Временный голос, у которого нашёлся хозяин. За кем уже есть запись, тот остаётся.
		if _, err := tx.Exec(ctx, `
			DELETE FROM participant p WHERE run_id = $1 AND NOT (id = ANY($2::uuid[]))
				AND NOT EXISTS (SELECT 1 FROM segment WHERE participant_id = p.id)`, run.ID, known); err != nil {
			return err
		}
		for _, m := range run.Music {
			if _, err := tx.Exec(ctx, `
				INSERT INTO music (id, run_id, path, started_at, ended_at, position_start, position_end)
				VALUES ($1, $2, $3, $4, $5, $6, $7) ON CONFLICT (id) DO NOTHING`,
				m.ID, run.ID, m.Path, m.Started, m.Ended, m.From, m.To); err != nil {
				return err
			}
		}
		if after && !before {
			return step(ctx, tx, RecordingReady, session)
		}
		return nil
	})
}

// PutSegment сохраняет кусок записи, не держа его в памяти. Отдаёт хеш: по нему сервис
// стола сверяет копию, прежде чем стереть свою.
func (s *Store) PutSegment(ctx context.Context, run string, g Segment, body io.Reader) (string, error) {
	var erased bool
	err := s.db.QueryRow(ctx, `
		SELECT g.erased FROM run r JOIN game g USING (session_id) WHERE r.id = $1`, run).Scan(&erased)
	if errors.Is(err, pgx.ErrNoRows) || erased {
		return "", ErrGone
	} else if err != nil {
		return "", err
	}
	var mine bool
	if err := s.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM participant WHERE id = $1 AND run_id = $2)`,
		g.ParticipantID, run).Scan(&mine); err != nil {
		return "", err
	} else if !mine {
		return "", ErrNotFound
	}

	file, err := os.CreateTemp(filepath.Join(s.dir, "segments"), "*.part")
	if err != nil {
		return "", err
	}
	defer os.Remove(file.Name())
	sum := sha256.New()
	size, err := io.Copy(io.MultiWriter(file, sum), body)
	if err = errors.Join(err, file.Sync(), file.Close()); err != nil {
		return "", err
	}
	if err := os.Rename(file.Name(), s.segmentPath(g.ID)); err != nil {
		return "", err
	}
	// Ответ мог не дойти, и кусок прислали снова: он уже записан, второй раз распознавать его незачем.
	_, err = s.db.Exec(ctx, `
		INSERT INTO segment (id, run_id, participant_id, started_at, ended_at, bytes)
		SELECT $1, $2, $3, $4, $5, $6 ON CONFLICT (id) DO NOTHING`,
		g.ID, run, g.ParticipantID, g.Started, g.Ended, size)
	var broken *pgconn.PgError
	if errors.As(err, &broken) && broken.Code == "23503" { // пока кусок ехал, игру стёрли
		return "", errors.Join(ErrGone, os.Remove(s.segmentPath(g.ID)))
	}
	return hex.EncodeToString(sum.Sum(nil)), err
}

// Runs — заходы игр со всем, что в них записано и распознано.
func (s *Store) Runs(ctx context.Context, sessions []string) (map[string][]*Run, error) {
	out := map[string][]*Run{}
	byID := map[string]*Run{}
	var ids []string
	rows, _ := s.db.Query(ctx, `
		SELECT id::text, session_id::text, room_url, status, detail, created_at, joined_at, left_at, waiting
		FROM run WHERE session_id = ANY($1::uuid[]) ORDER BY created_at, id`, sessions)
	for rows.Next() {
		run := &Run{Participants: []Participant{}, Music: []Music{}, Segments: []Segment{}, Utterances: []Utterance{}}
		var session string
		if err := rows.Scan(&run.ID, &session, &run.RoomURL, &run.Status, &run.Detail, &run.Created, &run.Joined,
			&run.Left, &run.Waiting); err != nil {
			return nil, err
		}
		out[session] = append(out[session], run)
		byID[run.ID] = run
		ids = append(ids, run.ID)
	}
	if err := rows.Err(); err != nil || len(ids) == 0 {
		return out, err
	}

	people, err := all[Participant](ctx, s, `
		SELECT id::text, jitsi_id, display_name, bind, run_id::text FROM participant
		WHERE run_id = ANY($1::uuid[]) ORDER BY display_name, id`, ids)
	if err != nil {
		return nil, err
	}
	for _, p := range people {
		byID[p.RunID].Participants = append(byID[p.RunID].Participants, p)
	}
	music, err := all[Music](ctx, s, `
		SELECT id::text, path, started_at, ended_at, position_start, position_end, run_id::text FROM music
		WHERE run_id = ANY($1::uuid[]) ORDER BY started_at, id`, ids)
	if err != nil {
		return nil, err
	}
	for _, m := range music {
		byID[m.RunID].Music = append(byID[m.RunID].Music, m)
	}
	segments, err := all[Segment](ctx, s, `
		SELECT id::text, participant_id::text, started_at, ended_at, bytes, status, run_id::text FROM segment
		WHERE run_id = ANY($1::uuid[]) ORDER BY started_at, id`, ids)
	if err != nil {
		return nil, err
	}
	for _, g := range segments {
		byID[g.RunID].Segments = append(byID[g.RunID].Segments, g)
	}
	said, err := all[Utterance](ctx, s, `
		SELECT u.id::text, s.participant_id::text, u.text, u.confidence, u.started_at, u.ended_at, s.run_id::text
		FROM utterance u JOIN segment s ON s.id = u.segment_id
		WHERE s.run_id = ANY($1::uuid[]) ORDER BY u.started_at, u.id`, ids)
	if err != nil {
		return nil, err
	}
	for _, u := range said {
		byID[u.RunID].Utterances = append(byID[u.RunID].Utterances, u)
	}
	for _, run := range byID {
		run.Status = shown(run)
	}
	return out, nil
}

// shown — что с заходом на самом деле: бот вышел, но запись может ещё ехать или распознаваться.
func shown(run *Run) string {
	if run.Status != "ready" && run.Status != "error" {
		return run.Status
	}
	if run.Waiting > 0 {
		return "stopping"
	}
	for _, g := range run.Segments {
		if g.Status == "pending" || g.Status == "transcribing" {
			return "transcribing"
		}
	}
	return run.Status
}

func all[T any](ctx context.Context, s *Store, sql string, args ...any) ([]T, error) {
	rows, _ := s.db.Query(ctx, sql, args...)
	return pgx.CollectRows(rows, pgx.RowToStructByPos[T])
}
