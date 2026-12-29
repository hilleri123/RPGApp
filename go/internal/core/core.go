// Package core — ядро на Go: HTTP-ручки, сокеты лобби, стола и наблюдателя, очередь стола,
// журнал изменений и итоги игры. Таблицы, ключи Redis и вид JSON остались те же, что у ядра на Python.
package core

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"rpg/internal/auth"
)

// Server — ядро. Поля заполняет main.
type Server struct {
	DB *pgxpool.Pool
	// Redis — очередь стола, мир идущей игры (launched:{id}), лобби и отметки сообщений.
	Redis *redis.Client
	// Keys проверяет токены людей открытым ключом auth.
	Keys *auth.Verifier
	// Accounts продлевает вход и знает учётные записи. Без него ядро всё равно пускает
	// тех, чей короткий токен ещё жив.
	Accounts *Accounts
	// SecretKey — ключ, которым ядро на Python подписывало входы до появления auth.
	SecretKey string
	// CookieSecure — сайт открыт по HTTPS: куки только по нему и для окна Telegram.
	CookieSecure bool
	// TablePublicURL — адрес сервиса стола для браузера мастера (TABLE_PUBLIC_URL).
	TablePublicURL string
	// Transcript — сервис записей стола и итогов игры.
	Transcript *Transcript
	// FeedbackDir — папка комментариев тестировщика. Только на деве: пустая — ручек нет.
	FeedbackDir string
	// Rules — сервис правил: проверка карточек.
	Rules *Rules
	// Media — файлы картинок, том /media.
	Media *Media
	// Yandex — модель и картинки для черновика стола; пустой ключ — без них.
	Yandex *Yandex
	Log    *slog.Logger
	// Bot — уведомления бота Telegram через RabbitMQ.
	Bot *Bot
	// Outbox — события outbox_event сервису transcript через RabbitMQ.
	Outbox *Outbox
	// Incidents — журнал происшествий (incidents.go): паники, ошибки, 5xx и «нет у Go» со слепком.
	Incidents *Incidents

	// tablePolled — когда сервис стола последний раз спрашивал состояние (unix), для сводки.
	tablePolled atomic.Int64

	lobbies lobbyHub
	// sessions — сокеты столов: выгнанного Go закрывает сам.
	sessions sessionHub
	// observers — сокеты наблюдателей.
	observers observerHub
	// changes — доставка журнала стола сокетам Go.
	changes changeHub

	own *http.ServeMux
}

// Handler — входная дверь.
func (s *Server) Handler() http.Handler {
	s.own = http.NewServeMux()
	s.routes(s.own)
	return s.Incidents.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h := s.ownHandler(r); h != nil {
			h.ServeHTTP(w, r)
			return
		}
		s.notFound(w, r)
	}))
}

// ownHandler — ручка ядра. Браузер приходит с /api (так его зовёт nginx или Next.js),
// сервисы — без: ядро понимает оба вида.
func (s *Server) ownHandler(r *http.Request) http.Handler {
	path := r.URL.Path
	if rest, ok := strings.CutPrefix(path, "/api/"); ok {
		path = "/" + rest
	}
	probe := r.Clone(r.Context())
	probe.URL.Path, probe.URL.RawPath = path, ""
	if _, pattern := s.own.Handler(probe); pattern == "" {
		return nil
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.URL.Path, r.URL.RawPath = path, ""
		s.own.ServeHTTP(w, r) // сам разбирает {scenario_id} и прочие части пути
	})
}

// notFound — такой ручки нет: 404, как FastAPI на незнакомый путь. В журнал — на случай, если
// это ручка, которую забыли перенести (сканеры сайта сюда тоже попадают).
func (s *Server) notFound(w http.ResponseWriter, r *http.Request) {
	s.Log.Warn("нет такой ручки", "method", r.Method, "path", r.URL.Path)
	fail(w, http.StatusNotFound, "Not Found")
}

// brokenData — данные не по модели (на них падал и Python): 500, и в журнал — что не так.
func (s *Server) brokenData(w http.ResponseWriter, r *http.Request, what string, args ...any) {
	s.Log.ErrorContext(r.Context(), "данные не по модели", append([]any{"path", r.URL.Path, "what", what}, args...)...)
	fail(w, http.StatusInternalServerError, "Данные записаны не так, как ждёт ядро: "+what)
}

func (s *Server) routes(mux *http.ServeMux) {
	mux.HandleFunc("GET /auth/me", s.me)
	mux.HandleFunc("GET /health", s.health)
	s.incidentRoutes(mux)
	s.signInRoutes(mux)
	s.mediaRoutes(mux)
	s.userEditRoutes(mux)
	s.tableTicketRoutes(mux)
	s.reportRoutes(mux)
	s.approachPackRoutes(mux)
	s.deleteRoutes(mux)
	s.flaticonRoutes(mux)
	s.lineageRoutes(mux)
	s.archiveRoutes(mux)
	s.chronicleRoutes(mux)
	s.seedRoutes(mux)
	s.visibleRoutes(mux)
	s.observerRoutes(mux)
	s.sessionListRoutes(mux)
	s.sessionFinishRoutes(mux)
	s.tableStateRoutes(mux)
	s.courseRoutes(mux)
	s.feedbackRoutes(mux)
	s.scenarioRoutes(mux)
	s.noteRoutes(mux)
	s.counterRoutes(mux)
	s.tagRoutes(mux)
	s.todoRoutes(mux)
	s.frontRoutes(mux)
	s.locationRoutes(mux)
	s.storyBeatRoutes(mux)
	s.npcRoutes(mux)
	s.itemRoutes(mux)
	s.characterRoutes(mux)
	s.templateRoutes(mux)
	s.entityPackRoutes(mux)
	s.namePackRoutes(mux)
	s.searchRoutes(mux)
	s.libraryRoutes(mux)
	s.audioRoutes(mux)
	s.ruleEditorRoutes(mux)
	s.imageRoutes(mux)
	s.templateListRoutes(mux)
	s.profileRoutes(mux)
	s.apiTokenRoutes(mux)
	mux.HandleFunc("GET /scenarios/{id}/assistant", s.assistant)
	mux.HandleFunc("POST /scenarios/{id}/assistant", s.assistant)
	s.masterAPIRoutes(mux)
	s.accessGroupRoutes(mux)
	s.campaignRoutes(mux)
	s.applicationRoutes(mux)
	s.masterApplicationRoutes(mux)
	s.appGrantRoutes(mux)
	s.launchedRoutes(mux)
	s.containerRoutes(mux)
	s.walletRoutes(mux)
	s.lobbyRoutes(mux)
	s.botRoutes(mux)
	s.launchRoutes(mux)
	s.testTableRoutes(mux)
	s.gameStartRoutes(mux)
	s.applicationEditRoutes(mux)
}

// failure — ответ с ошибкой в том виде, в каком его ждёт клиент: {"detail": "..."}.
type failure struct {
	status int
	detail string
	// problems — ошибки разбора тела, как их отдаёт FastAPI: detail — список.
	problems []problem
}

// Is — для errors.Is: из-за среза problems failure несравним через ==, поэтому сравниваем сами.
func (f failure) Is(target error) bool {
	t, ok := target.(failure)
	return ok && t.status == f.status && t.detail == f.detail && len(t.problems) == 0 && len(f.problems) == 0
}

// coded — ошибка с машинным кодом, по нему клиент решает, что делать (stale_card).
type coded struct {
	failure
	code string
}

func (c coded) Error() string { return c.detail }

func (f failure) Error() string { return f.detail }

func fail(w http.ResponseWriter, status int, detail string) {
	write(w, status, map[string]string{"detail": detail})
}

func write(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// statusClientGone — клиент закрыл запрос, не дождавшись ответа (499, как у nginx). Отвечать уже
// некому, а 5xx попал бы в журнал происшествий.
const statusClientGone = 499

// answer пишет ответ ручки или её ошибку.
func (s *Server) answer(w http.ResponseWriter, r *http.Request, body any, err error) {
	var f failure
	var c coded
	var d detailed
	switch {
	case err == nil:
		write(w, http.StatusOK, body)
	case errors.As(err, &f) && f.problems != nil:
		write(w, f.status, map[string]any{"detail": f.problems})
	case errors.As(err, &d):
		write(w, d.status, map[string]any{"detail": d.detail})
	case errors.As(err, &c):
		write(w, c.status, map[string]string{"detail": c.detail, "code": c.code})
	case errors.As(err, &f):
		fail(w, f.status, f.detail)
	case errors.Is(err, context.Canceled) && r.Context().Err() != nil:
		// Клиент ушёл, не дождавшись ответа: ошибки сервера тут нет.
		s.Log.Info("клиент ушёл до ответа", "path", r.URL.Path)
		fail(w, statusClientGone, "Клиент ушёл до ответа")
	default:
		s.Log.ErrorContext(r.Context(), "ручка упала", "path", r.URL.Path, "err", err)
		fail(w, http.StatusInternalServerError, "Внутренняя ошибка сервера")
	}
}

// health — жив ли сервер.
func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	write(w, http.StatusOK, map[string]string{"status": "ok"})
}
