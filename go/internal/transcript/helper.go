package transcript

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Помощник сам приходит за работой. Взятое закрепляется за ним на срок: если он упал,
// работа вернётся в очередь. После maxAttempts неудач её больше не предлагают, и итоги
// собираются без неё.
const (
	segmentLease = 20 * time.Minute
	recapLease   = 30 * time.Minute
	maxAttempts  = 3
)

const recapSystem = "Ты летописец настольной ролевой игры. По репликам игроков, хронике и ходам напиши " +
	"связный пересказ сыгранной сессии на русском: что произошло, кто что сделал, чем " +
	"закончилось. Пиши от третьего лица, по именам персонажей, в порядке событий, абзацами, " +
	"без заголовков и списков. Пиши только то, что прямо есть во входе: не добавляй чувств, " +
	"описаний и развязок от себя и не упоминай, чего во входе нет. Броски и числа не " +
	"перечисляй, говори об исходе: удалось, удалось с ценой, не удалось. Внеигровую " +
	"болтовню опусти."

// Outcome — чем кончилась работа помощника: ровно одно из полей.
type Outcome struct {
	Phrases *[]Phrase `json:"phrases"`
	Text    *string   `json:"text"`
	Error   *string   `json:"error"`
	// Release: помощника остановили посреди работы, попытка не считается.
	Release bool `json:"release"`
}

type Phrase struct {
	Start      int      `json:"start_ms"`
	End        int      `json:"end_ms"`
	Text       string   `json:"text"`
	Confidence *float64 `json:"confidence"`
}

type SegmentJob struct {
	ID       string `json:"id"`
	Duration int64  `json:"duration_ms"`
}

type RecapJob struct {
	ID     string `json:"id"`
	System string `json:"system"`
	Source string `json:"source"`
}

// Seen запоминает, что помощник в сети.
func (s *Store) Seen(ctx context.Context) error {
	_, err := s.db.Exec(ctx, `
		INSERT INTO helper (seen_at) VALUES (now()) ON CONFLICT (one) DO UPDATE SET seen_at = now()`)
	return err
}

// spoken сообщает, что речь игры распознана вся, если это так.
func spoken(ctx context.Context, tx pgx.Tx, segment string) error {
	var session string
	err := tx.QueryRow(ctx, `
		SELECT session_id::text FROM game WHERE `+heard+` AND session_id = (
			SELECT r.session_id FROM segment s JOIN run r ON r.id = s.run_id WHERE s.id = $1)`, segment).Scan(&session)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	} else if err != nil {
		return err
	}
	return step(ctx, tx, SpeechReady, session)
}

// ClaimSegment отдаёт помощнику следующий кусок записи или nil.
func (s *Store) ClaimSegment(ctx context.Context) (*SegmentJob, error) {
	var job *SegmentJob
	return job, s.tx(ctx, func(tx pgx.Tx) error {
		job = nil
		// Помощник трижды взял кусок и не вернул ничего: дело в куске.
		rows, _ := tx.Query(ctx, `
			UPDATE segment SET status = 'error', error = CASE error WHEN '' THEN 'Помощник не справился с записью' ELSE error END
			WHERE status = 'transcribing' AND claimed_at < now() - $1::interval AND attempts >= $2
			RETURNING id::text`, segmentLease, maxAttempts)
		hopeless, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		for _, id := range hopeless {
			if err := spoken(ctx, tx, id); err != nil {
				return err
			}
		}
		var found SegmentJob
		var length time.Duration
		err = tx.QueryRow(ctx, `
			UPDATE segment SET status = 'transcribing', claimed_at = now(), attempts = attempts + 1 WHERE id = (
				SELECT id FROM segment
				WHERE (status = 'pending' OR status = 'transcribing' AND claimed_at < now() - $1::interval) AND attempts < $2
				ORDER BY attempts, started_at, id LIMIT 1 FOR UPDATE SKIP LOCKED)
			RETURNING id::text, ended_at - started_at`, segmentLease, maxAttempts).Scan(&found.ID, &length)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		} else if err != nil {
			return err
		}
		found.Duration = max(length.Milliseconds(), 0)
		job = &found
		return nil
	})
}

// FinishSegment принимает речь куска, ошибку или возврат.
func (s *Store) FinishSegment(ctx context.Context, id string, done Outcome) error {
	return s.tx(ctx, func(tx pgx.Tx) error {
		var started time.Time
		var attempts int
		err := tx.QueryRow(ctx, `
			SELECT started_at, attempts FROM segment WHERE id = $1 AND status = 'transcribing' FOR UPDATE`, id,
		).Scan(&started, &attempts)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrStale
		} else if err != nil {
			return err
		}
		switch {
		case done.Release:
			_, err := tx.Exec(ctx, `
				UPDATE segment SET status = 'pending', claimed_at = NULL, attempts = greatest(attempts - 1, 0) WHERE id = $1`, id)
			return err
		case done.Error != nil:
			status := "pending"
			if attempts >= maxAttempts {
				status = "error"
			}
			if _, err := tx.Exec(ctx, `UPDATE segment SET status = $2, error = $3 WHERE id = $1`,
				id, status, cut(*done.Error, 2000)); err != nil {
				return err
			}
		default:
			for _, p := range *done.Phrases {
				from := started.Add(time.Duration(max(p.Start, 0)) * time.Millisecond)
				to := started.Add(time.Duration(max(p.End, p.Start, 0)) * time.Millisecond)
				if _, err := tx.Exec(ctx, `
					INSERT INTO utterance (segment_id, text, confidence, started_at, ended_at) VALUES ($1, $2, $3, $4, $5)`,
					id, p.Text, p.Confidence, from, to); err != nil {
					return err
				}
			}
			if _, err := tx.Exec(ctx, `UPDATE segment SET status = 'ready', error = '' WHERE id = $1`, id); err != nil {
				return err
			}
		}
		return spoken(ctx, tx, id)
	})
}

// ClaimRecap отдаёт игру, которую пора пересказать, или nil.
func (s *Store) ClaimRecap(ctx context.Context) (*RecapJob, error) {
	job := RecapJob{System: recapSystem}
	err := s.db.QueryRow(ctx, `
		UPDATE game SET recap_claimed_at = now(), recap_attempts = recap_attempts + 1 WHERE session_id = (
			SELECT session_id FROM game
			WHERE status = 'recap' AND recap IS NULL AND recap_attempts < $2
				AND (recap_claimed_at IS NULL OR recap_claimed_at < now() - $1::interval)
			ORDER BY recap_attempts, requested_at LIMIT 1 FOR UPDATE SKIP LOCKED)
		RETURNING session_id::text, recap_source`, recapLease, maxAttempts).Scan(&job.ID, &job.Source)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return &job, err
}

// FinishRecap принимает пересказ, ошибку или возврат.
func (s *Store) FinishRecap(ctx context.Context, session string, done Outcome) error {
	return s.tx(ctx, func(tx pgx.Tx) error {
		var attempts int
		err := tx.QueryRow(ctx, `
			SELECT recap_attempts FROM game
			WHERE session_id = $1 AND status = 'recap' AND recap IS NULL AND recap_claimed_at IS NOT NULL FOR UPDATE`,
			session).Scan(&attempts)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrStale
		} else if err != nil {
			return err
		}
		if done.Release {
			attempts = max(attempts-1, 0)
		}
		var text *string
		if done.Text != nil {
			clean := strings.TrimSpace(*done.Text)
			text = &clean
		}
		if _, err := tx.Exec(ctx, `
			UPDATE game SET recap = $2, recap_claimed_at = NULL, recap_attempts = $3 WHERE session_id = $1`,
			session, text, attempts); err != nil {
			return err
		}
		if text != nil || attempts >= maxAttempts {
			return step(ctx, tx, RecapReady, session)
		}
		return nil
	})
}

// cut обрезает текст по символам, а не по байтам.
func cut(text string, limit int) string {
	if letters := []rune(text); len(letters) > limit {
		return string(letters[:limit])
	}
	return text
}
