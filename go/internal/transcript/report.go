package transcript

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Report — что с итогами игры, для экрана мастера.
type Report struct {
	Status     string     `json:"status"`
	Error      string     `json:"error"`
	FileName   string     `json:"file_name"`
	Built      *time.Time `json:"built_at"`
	Sent       *time.Time `json:"sent_at"`
	HelperSeen *time.Time `json:"worker_seen_at"`
}

// Report отдаёт состояние итогов. Игра, о которой сервис не слышал, — просто без итогов.
func (s *Store) Report(ctx context.Context, session string) (Report, error) {
	var r Report
	err := s.db.QueryRow(ctx, `
		SELECT coalesce(g.status, ''), coalesce(g.error, ''), coalesce(g.file_name, ''), g.built_at, g.sent_at,
			(SELECT seen_at FROM helper)
		FROM (SELECT 1) one LEFT JOIN game g ON g.session_id = $1`, session,
	).Scan(&r.Status, &r.Error, &r.FileName, &r.Built, &r.Sent, &r.HelperSeen)
	return r, err
}

// Order заказывает итоги заново. now — не ждать помощника, взять то, что есть. Иначе
// пересказ пишется заново: с прошлой сборки могла распознаться речь.
func (s *Store) Order(ctx context.Context, session string, now bool) error {
	return s.tx(ctx, func(tx pgx.Tx) error {
		done, err := tx.Exec(ctx, `
			INSERT INTO game (session_id, status, skip_ai, requested_at, checked_at) VALUES ($1, 'waiting', $2, now(), now())
			ON CONFLICT (session_id) DO UPDATE SET status = 'waiting', error = '', skip_ai = $2, requested_at = now(),
				checked_at = now(), sent_at = NULL, course = NULL, recap_claimed_at = NULL, recap_attempts = 0,
				recap = CASE WHEN $2 THEN game.recap END
			WHERE NOT game.erased`, session, now)
		if err != nil {
			return err
		} else if done.RowsAffected() == 0 {
			return ErrGone
		}
		return step(ctx, tx, ReportRequested, session)
	})
}

// open заводит итоги законченной игры. Второй раз то же событие ничего не меняет.
func (s *Store) open(ctx context.Context, session string) error {
	_, err := s.db.Exec(ctx, `
		INSERT INTO game (session_id, status, requested_at, checked_at) VALUES ($1, 'waiting', now(), now())
		ON CONFLICT (session_id) DO UPDATE SET status = 'waiting', requested_at = now(), checked_at = now()
		WHERE NOT game.erased AND game.status = ''`, session)
	return err
}

// CheckWaiting напоминает об итогах, которые давно ждут: у помощника мог выйти срок,
// а брокер — потерять очередь.
func (s *Store) CheckWaiting(ctx context.Context, every time.Duration) error {
	return s.tx(ctx, func(tx pgx.Tx) error {
		rows, _ := tx.Query(ctx, `
			UPDATE game SET checked_at = now()
			WHERE status IN ('waiting', 'recap', 'building') AND checked_at < now() - $1::interval
			RETURNING session_id::text`, every)
		late, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		for _, session := range late {
			if err := step(ctx, tx, ReportCheck, session); err != nil {
				return err
			}
		}
		return nil
	})
}

// Builder ведёт итоги по шагам: ждать речь → ждать пересказ → собрать PDF → позвать бота.
type Builder struct {
	Store  *Store
	Course func(ctx context.Context, session string) ([]byte, error)
	// Compile подменяют тесты: TeX есть только в образе сервиса.
	Compile func(ctx context.Context, source string) ([]byte, error)
	// Helper: помощник вообще заведён. Нет — ждать нечего.
	Helper bool
	// Wait — сколько ждать помощника: это домашняя машина, она может быть выключена.
	Wait time.Duration
	Log  *slog.Logger
}

func NewBuilder(store *Store, core *Core, helper bool, wait time.Duration, log *slog.Logger) *Builder {
	return &Builder{Store: store, Course: core.Course, Compile: compilePDF, Helper: helper, Wait: wait, Log: log}
}

// Handle выполняет одно событие. Повтор безвреден.
func (b *Builder) Handle(ctx context.Context, e Event) error {
	if _, err := uuid.Parse(e.SessionID); err != nil {
		return permanentError{fmt.Errorf("событие без игры: %w", err)}
	}
	switch e.Event {
	case SessionInterrupted, SessionDeleted:
		return b.Store.erase(ctx, e.SessionID)
	case SessionFinished:
		if err := b.Store.open(ctx, e.SessionID); err != nil {
			return err
		}
	case ReportRequested, RecordingReady, SpeechReady, RecapReady, ReportCheck:
	default:
		return permanentError{fmt.Errorf("незнакомое событие %q", e.Event)}
	}
	return b.advance(ctx, e.SessionID)
}

// Failed: шаг не вышел и больше повторяться не будет. Мастер увидит ошибку и кнопку «Повторить».
func (b *Builder) Failed(ctx context.Context, e Event, trouble error) error {
	if _, err := uuid.Parse(e.SessionID); err != nil {
		return nil
	}
	_, err := b.Store.db.Exec(ctx, `
		UPDATE game SET status = 'error', error = $2
		WHERE session_id = $1 AND status IN ('waiting', 'recap', 'building')`, e.SessionID, cut(trouble.Error(), 2000))
	return err
}

type state struct {
	status    string
	skip      bool
	requested time.Time
	course    []byte
	recap     *string
	attempts  int
	claimed   *time.Time
	heard     bool
}

func (b *Builder) advance(ctx context.Context, session string) error {
	var g state
	err := b.Store.db.QueryRow(ctx, `
		SELECT status, skip_ai, requested_at, course, recap, recap_attempts, recap_claimed_at, `+heard+`
		FROM game WHERE session_id = $1 AND status IN ('waiting', 'recap', 'building')`, session,
	).Scan(&g.status, &g.skip, &g.requested, &g.course, &g.recap, &g.attempts, &g.claimed, &g.heard)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	} else if err != nil {
		return err
	}
	if g.course == nil {
		// Берём один раз и храним: к сборке персонажи могли сыграть уже в другой игре.
		g.course, err = b.Course(ctx, session)
		if errors.Is(err, ErrGone) {
			return b.Store.erase(ctx, session)
		} else if err != nil {
			return err
		}
		if fresh, err := b.change(ctx, session, g, `course = $3`, g.course); err != nil || !fresh {
			return err
		}
	}
	var course Course
	if err := json.Unmarshal(g.course, &course); err != nil {
		return permanentError{fmt.Errorf("ход игры не разобрать: %w", err)}
	}
	wait := b.Helper && !g.skip && time.Since(g.requested) < b.Wait
	if wait && g.status == "waiting" && !g.heard {
		return nil
	}
	if wait && g.status == "recap" && g.recap == nil &&
		(g.attempts < maxAttempts || g.claimed != nil && time.Since(*g.claimed) < recapLease) {
		return nil
	}
	runs, err := b.Store.Runs(ctx, []string{session})
	if err != nil {
		return err
	}
	entries := course.timeline(runs[session])
	if wait && g.status == "waiting" && g.recap == nil && len(entries) > 0 {
		_, err := b.change(ctx, session, g, `status = 'recap', recap_source = $3`, recapSource(entries))
		return err
	}
	return b.build(ctx, session, g, &course, entries)
}

// change правит итоги, если их не заказали заново, пока шаг выполнялся. Заказали —
// у нового заказа своё событие.
func (b *Builder) change(ctx context.Context, session string, g state, set string, args ...any) (bool, error) {
	done, err := b.Store.db.Exec(ctx, `
		UPDATE game SET checked_at = now(), `+set+`
		WHERE session_id = $1 AND requested_at = $2 AND status IN ('waiting', 'recap', 'building')`,
		append([]any{session, g.requested}, args...)...)
	return done.RowsAffected() > 0, err
}

// ReportEvent — письмо боту: что и кому разослать.
type ReportEvent struct {
	Event    string `json:"event"`
	Build    string `json:"build"`
	FileName string `json:"file_name"`
	Caption  string `json:"caption"`
	Recipients
}

func (b *Builder) build(ctx context.Context, session string, g state, course *Course, entries []Entry) error {
	build := uuid.NewString()
	if fresh, err := b.change(ctx, session, g, `status = 'building', build = $3`, build); err != nil || !fresh {
		return err
	}
	if len(entries) == 0 && len(course.Characters) == 0 {
		_, err := b.change(ctx, session, g, `status = 'empty', built_at = now()`)
		return err
	}
	recap := ""
	if g.recap != nil {
		recap = *g.recap
	}
	source, err := renderTex(course, entries, recap)
	if err != nil {
		return permanentError{err}
	}
	pdf, err := b.Compile(ctx, source)
	if err != nil {
		return err
	}
	part := b.Store.reportPath(session) + ".part"
	if err := errors.Join(os.WriteFile(part, pdf, 0o644), os.Rename(part, b.Store.reportPath(session))); err != nil {
		return err
	}
	caption := fmt.Sprintf("Итоги игры «%s»", course.Title)
	if course.Started != nil {
		caption += ", " + local(course.Started, "02.01.2006")
	}
	kept := false
	err = b.Store.tx(ctx, func(tx pgx.Tx) error {
		done, err := tx.Exec(ctx, `
			UPDATE game SET status = 'ready', file_name = $3, built_at = now(), sent_at = NULL, sent_to = '{}'
			WHERE session_id = $1 AND build = $2 AND status = 'building'`, session, build, fileName(course))
		if kept = err == nil && done.RowsAffected() > 0; !kept || course.Recipients.empty() {
			return err
		}
		return emit(ctx, tx, ReportsQueue, ReportEvent{ReportReady, build, fileName(course), caption, course.Recipients})
	})
	if err != nil || !kept { // !kept: пока PDF собирался, итоги заказали заново
		return err
	}
	b.Log.Info("итоги собраны", "session", session)
	return nil
}

// ReportFile — путь к PDF и имя, под которым его скачают.
func (s *Store) ReportFile(ctx context.Context, where, value string) (path, name string, err error) {
	var session string
	err = s.db.QueryRow(ctx, `
		SELECT session_id::text, file_name FROM game WHERE `+where+` = $1 AND file_name <> ''`, value).Scan(&session, &name)
	if errors.Is(err, pgx.ErrNoRows) {
		err = ErrNotFound
	}
	return s.reportPath(session), name, err
}

// Delivery записывает, что бот берётся отправить PDF в этот чат. Нет — туда уже отправляли.
func (s *Store) Delivery(ctx context.Context, build string, chat int64) (bool, error) {
	done, err := s.db.Exec(ctx, `
		UPDATE game SET sent_to = array_append(sent_to, $2) WHERE build = $1 AND status IN ('ready', 'sent') AND NOT ($2 = ANY(sent_to))`,
		build, chat)
	return done.RowsAffected() > 0, err
}

// Undelivered: Telegram не ответил, бот попробует этот чат ещё раз.
func (s *Store) Undelivered(ctx context.Context, build string, chat int64) error {
	_, err := s.db.Exec(ctx, `UPDATE game SET sent_to = array_remove(sent_to, $2) WHERE build = $1`, build, chat)
	return err
}

func (s *Store) Sent(ctx context.Context, build string) error {
	_, err := s.db.Exec(ctx, `
		UPDATE game SET status = 'sent', sent_at = now() WHERE build = $1 AND status = 'ready'`, build)
	return err
}
