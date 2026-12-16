package transcript

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Кусок записи — три минуты одного игрока, это пара мегабайт. Больше 40 МБ — что-то не так.
const maxSegment = 40 << 20

// Server — HTTP сервиса. Каждая ручка требует права в токене вызывающего сервиса.
type Server struct {
	Store *Store
	// Scopes проверяет токен и отдаёт права.
	Scopes func(ctx context.Context, token string) ([]string, error)
	Log    *slog.Logger
}

type failure struct {
	status int
	text   string
}

func (f failure) Error() string { return f.text }

type handler func(w http.ResponseWriter, r *http.Request) (any, error)

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		if err := s.Store.db.Ping(r.Context()); err != nil {
			http.Error(w, "нет базы", http.StatusServiceUnavailable)
			return
		}
		reply(w, http.StatusOK, map[string]bool{"ok": true})
	})
	for pattern, route := range map[string]struct {
		scope string
		do    handler
	}{
		// Сервис стола сдаёт запись.
		"PUT /runs/{id}":                    {"table", s.putRun},
		"PUT /runs/{id}/segments/{segment}": {"table", s.putSegment},
		// Помощник на домашней машине.
		"POST /helper/segments/claim":       {"ai-jobs", s.claimSegment},
		"GET /helper/segments/{id}/audio":   {"ai-jobs", s.audio},
		"POST /helper/segments/{id}/result": {"ai-jobs", s.segmentResult},
		"POST /helper/recaps/claim":         {"ai-jobs", s.claimRecap},
		"POST /helper/recaps/{id}/result":   {"ai-jobs", s.recapResult},
		// Ядро показывает записи и итоги людям.
		"GET /runs":                  {"transcript", s.runs},
		"GET /segments/{id}/audio":   {"transcript", s.audio},
		"GET /games/{id}/report":     {"transcript", s.report},
		"POST /games/{id}/report":    {"transcript", s.order},
		"GET /games/{id}/report.pdf": {"transcript", s.gamePDF},
		// Бот рассылает PDF.
		"GET /builds/{id}/report.pdf":           {"reports", s.buildPDF},
		"PUT /builds/{id}/deliveries/{chat}":    {"reports", s.delivery},
		"DELETE /builds/{id}/deliveries/{chat}": {"reports", s.undelivered},
		"POST /builds/{id}/sent":                {"reports", s.sent},
	} {
		mux.HandleFunc(pattern, s.guarded(route.scope, route.do))
	}
	return mux
}

func reply(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func (s *Server) fail(w http.ResponseWriter, r *http.Request, err error) {
	var known failure
	var large *http.MaxBytesError
	status, text := http.StatusInternalServerError, "Внутренняя ошибка"
	switch {
	case errors.As(err, &known):
		status, text = known.status, known.text
	case errors.As(err, &large):
		status, text = http.StatusRequestEntityTooLarge, "Слишком большой запрос"
	case errors.Is(err, ErrGone):
		status, text = http.StatusGone, "Запись больше не нужна"
	case errors.Is(err, ErrStale):
		status, text = http.StatusConflict, "Эту работу уже не ждут"
	case errors.Is(err, ErrNotFound):
		status, text = http.StatusNotFound, "Не найдено"
	case r.Context().Err() != nil: // вызывающий ушёл, отвечать некому
		return
	default:
		s.Log.Error("запрос не выполнен", "path", r.URL.Path, "err", err)
	}
	reply(w, status, map[string]string{"detail": text})
}

var uuidLike = regexp.MustCompile(`^[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}$`)

// guarded пускает только сервис с нужным правом.
func (s *Server) guarded(scope string, do handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		raw, found := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		scopes, err := s.Scopes(r.Context(), raw)
		if !found || err != nil {
			s.fail(w, r, failure{http.StatusUnauthorized, "Нужен токен сервиса"})
			return
		}
		if !slices.Contains(scopes, scope) {
			s.fail(w, r, failure{http.StatusForbidden, "У сервиса нет права " + scope})
			return
		}
		for _, name := range []string{"id", "segment"} {
			value := r.PathValue(name)
			if value != "" && !uuidLike.MatchString(value) {
				s.fail(w, r, ErrNotFound)
				return
			}
			r.SetPathValue(name, strings.ToLower(value)) // по id названы файлы
		}
		limit := int64(8 << 20)
		if r.PathValue("segment") != "" {
			limit = maxSegment
		}
		r.Body = http.MaxBytesReader(w, r.Body, limit)
		if scope == "ai-jobs" {
			if err := s.Store.Seen(r.Context()); err != nil {
				s.fail(w, r, err)
				return
			}
		}
		body, err := do(w, r)
		if err != nil {
			s.fail(w, r, err)
		} else if body != nil {
			reply(w, http.StatusOK, body)
		}
	}
}

var ok = map[string]bool{"ok": true}

func read(r *http.Request, into any) error {
	err := json.NewDecoder(r.Body).Decode(into)
	var large *http.MaxBytesError
	if err != nil && !errors.As(err, &large) {
		return failure{http.StatusUnprocessableEntity, "Не разобрать запрос"}
	}
	return err
}

// ── Сервис стола ────────────────────────────────────────────────────────────

var (
	runStatuses = []string{"joining", "lobby", "live", "stopping", "ready", "error"}
	bindLike    = regexp.MustCompile(`^$|^master$|^observer:.+$|^character:[0-9a-fA-F-]{36}$`)
)

func (run *Run) valid() bool {
	session, found := strings.CutPrefix(run.Label, "session:")
	good := found && uuidLike.MatchString(session) && slices.Contains(runStatuses, run.Status) && !run.Created.IsZero()
	for _, p := range run.Participants {
		good = good && uuidLike.MatchString(p.ID) && bindLike.MatchString(p.Bind)
	}
	for _, m := range run.Music {
		good = good && uuidLike.MatchString(m.ID) && !strings.Contains(m.Path, "..")
	}
	return good
}

func (s *Server) putRun(_ http.ResponseWriter, r *http.Request) (any, error) {
	var run Run
	if err := read(r, &run); err != nil {
		return nil, err
	}
	run.ID = r.PathValue("id")
	if !run.valid() {
		return nil, failure{http.StatusUnprocessableEntity, "Заход описан неверно"}
	}
	return ok, s.Store.PutRun(r.Context(), run)
}

func (s *Server) putSegment(_ http.ResponseWriter, r *http.Request) (any, error) {
	query := r.URL.Query()
	started, errStarted := time.Parse(time.RFC3339, query.Get("started_at"))
	ended, errEnded := time.Parse(time.RFC3339, query.Get("ended_at"))
	participant := query.Get("participant_id")
	if errStarted != nil || errEnded != nil || !uuidLike.MatchString(participant) {
		return nil, failure{http.StatusUnprocessableEntity, "Кусок записи описан неверно"}
	}
	sum, err := s.Store.PutSegment(r.Context(), r.PathValue("id"), Segment{
		ID: r.PathValue("segment"), ParticipantID: participant, Started: started, Ended: ended,
	}, r.Body)
	if errors.Is(err, ErrNotFound) {
		return nil, failure{http.StatusConflict, "Сначала пришлите участника"}
	}
	return map[string]string{"sha256": sum}, err
}

// ── Помощник ────────────────────────────────────────────────────────────────

// work отвечает null, когда работы нет.
func work[T any](w http.ResponseWriter, job *T, err error) (any, error) {
	if err == nil {
		reply(w, http.StatusOK, job)
	}
	return nil, err
}

func (s *Server) claimSegment(w http.ResponseWriter, r *http.Request) (any, error) {
	job, err := s.Store.ClaimSegment(r.Context())
	return work(w, job, err)
}

func (s *Server) claimRecap(w http.ResponseWriter, r *http.Request) (any, error) {
	job, err := s.Store.ClaimRecap(r.Context())
	return work(w, job, err)
}

func outcome(r *http.Request, recap bool) (Outcome, error) {
	var done Outcome
	if err := read(r, &done); err != nil {
		return done, err
	}
	count := 0
	for _, given := range []bool{done.Phrases != nil, done.Text != nil, done.Error != nil, done.Release} {
		if given {
			count++
		}
	}
	good := count == 1 && (recap && done.Phrases == nil || !recap && done.Text == nil)
	if done.Text != nil && strings.TrimSpace(*done.Text) == "" {
		good = false
	}
	if done.Phrases != nil {
		for _, p := range *done.Phrases {
			good = good && p.Text != ""
		}
	}
	if !good {
		return done, failure{http.StatusUnprocessableEntity, "Нужно ровно одно: готовый текст, error или release"}
	}
	return done, nil
}

func (s *Server) segmentResult(_ http.ResponseWriter, r *http.Request) (any, error) {
	done, err := outcome(r, false)
	if err != nil {
		return nil, err
	}
	return ok, s.Store.FinishSegment(r.Context(), r.PathValue("id"), done)
}

func (s *Server) recapResult(_ http.ResponseWriter, r *http.Request) (any, error) {
	done, err := outcome(r, true)
	if err != nil {
		return nil, err
	}
	return ok, s.Store.FinishRecap(r.Context(), r.PathValue("id"), done)
}

func (s *Server) audio(w http.ResponseWriter, r *http.Request) (any, error) {
	w.Header().Set("Content-Type", "audio/ogg")
	http.ServeFile(w, r, s.Store.segmentPath(r.PathValue("id")))
	return nil, nil
}

// ── Ядро ────────────────────────────────────────────────────────────────────

func (s *Server) runs(_ http.ResponseWriter, r *http.Request) (any, error) {
	sessions := r.URL.Query()["session"]
	for _, id := range sessions {
		if !uuidLike.MatchString(id) {
			return nil, ErrNotFound
		}
	}
	return s.Store.Runs(r.Context(), sessions)
}

func (s *Server) report(_ http.ResponseWriter, r *http.Request) (any, error) {
	return s.Store.Report(r.Context(), r.PathValue("id"))
}

func (s *Server) order(_ http.ResponseWriter, r *http.Request) (any, error) {
	if err := s.Store.Order(r.Context(), r.PathValue("id"), r.URL.Query().Get("now") != ""); err != nil {
		return nil, err
	}
	return s.Store.Report(r.Context(), r.PathValue("id"))
}

func (s *Server) gamePDF(w http.ResponseWriter, r *http.Request) (any, error) {
	return s.pdf(w, r, "session_id")
}

func (s *Server) buildPDF(w http.ResponseWriter, r *http.Request) (any, error) {
	return s.pdf(w, r, "build")
}

func (s *Server) pdf(w http.ResponseWriter, r *http.Request, by string) (any, error) {
	path, name, err := s.Store.ReportFile(r.Context(), by, r.PathValue("id"))
	if err != nil {
		return nil, err
	}
	w.Header().Set("Content-Type", "application/pdf")
	w.Header().Set("Content-Disposition", `attachment; filename="report.pdf"; filename*=UTF-8''`+url.PathEscape(name))
	http.ServeFile(w, r, path)
	return nil, nil
}

// ── Бот ─────────────────────────────────────────────────────────────────────

func chat(r *http.Request) int64 {
	id, _ := strconv.ParseInt(r.PathValue("chat"), 10, 64)
	return id
}

func (s *Server) delivery(_ http.ResponseWriter, r *http.Request) (any, error) {
	first, err := s.Store.Delivery(r.Context(), r.PathValue("id"), chat(r))
	return map[string]bool{"send": first}, err
}

func (s *Server) undelivered(_ http.ResponseWriter, r *http.Request) (any, error) {
	return ok, s.Store.Undelivered(r.Context(), r.PathValue("id"), chat(r))
}

func (s *Server) sent(_ http.ResponseWriter, r *http.Request) (any, error) {
	return ok, s.Store.Sent(r.Context(), r.PathValue("id"))
}
