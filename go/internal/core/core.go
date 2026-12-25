// Package core — ядро на Go. Пока переезд идёт, оно стоит входной дверью перед ядром
// на Python: свои ручки обслуживает само, остальное передаёт дальше как есть.
package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"rpg/internal/auth"
)

// Server — ядро. Поля заполняет main.
type Server struct {
	DB *pgxpool.Pool
	// Redis — общий с ядром на Python: очередь стола и сигналы столам.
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
	// Python — адрес ядра на Python: всё, что ещё не переехало.
	Python *url.URL
	// PythonShell — оболочку и пакеты стола клиенту отдаёт Python, а Go только сверяет (CORE_SESSION_SHELL=python).
	PythonShell bool
	// NoPython — ядро без Python: Go никуда его не зовёт, оболочку и пакеты стола шлёт сам,
	// а чего не умеет — отказывает и пишет в журнал «нет у Go» (CORE_PYTHON=off).
	NoPython bool
	// Rules — сервис правил: проверка карточек.
	Rules *Rules
	// Media — файлы картинок, общий с Python том /media.
	Media *Media
	// Yandex — модель и картинки для черновика стола; пустой ключ — без них.
	Yandex *Yandex
	Log    *slog.Logger
	// Bot — уведомления бота Telegram через RabbitMQ.
	Bot *Bot
	// Outbox — события outbox_event сервису transcript через RabbitMQ.
	Outbox *Outbox

	lobbies lobbyHub
	// sessions — сокеты столов: выгнанного Go закрывает сам.
	sessions sessionHub
	// observers — сокеты наблюдателей; нужны, только когда Go держит их без Python.
	observers observerHub
	// changes — доставка журнала стола сокетам Go.
	changes changeHub

	own *http.ServeMux
	// rest — ядро на Python. Переехавшая ручка отдаёт ему то, что пока умеет только оно.
	rest *httputil.ReverseProxy
}

// Handler — входная дверь.
func (s *Server) Handler() http.Handler {
	s.own = http.NewServeMux()
	s.routes(s.own)
	s.rest = &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(s.Python)
			// Ядро на Python строит ссылки по адресу, на который к нему пришли.
			r.Out.Host = r.In.Host
			r.SetXForwarded()
		},
		// Музыка и выгрузки идут потоком: копить их здесь незачем.
		FlushInterval: -1,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if !errors.Is(err, context.Canceled) {
				s.Log.Warn("ядро на Python не ответило", "path", r.URL.Path, "err", err)
			}
			fail(w, http.StatusBadGateway, "Сервер недоступен, попробуйте ещё раз")
		},
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h := s.ownHandler(r); h != nil {
			h.ServeHTTP(w, r)
			return
		}
		s.toPython(w, r)
	})
}

// ownHandler — ручка, которая уже переехала. Браузер приходит с /api (так его зовёт nginx
// или Next.js), сервисы — без: ядро на Python понимает оба вида, и Go тоже.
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

// toPython отдаёт запрос ядру на Python как есть: так переехавшая ручка поступает с тем, что
// требует живого стола (идущая игра хранит своё состояние у Python). Тело ещё не прочитано.
func (s *Server) toPython(w http.ResponseWriter, r *http.Request) {
	if s.NoPython {
		// Без Python такой ручки нет вовсе: 404, как FastAPI на незнакомый путь. Журнал скажет,
		// если это была ручка, которую Go забыл.
		s.Log.Warn("нет у Go", "method", r.Method, "path", r.URL.Path)
		fail(w, http.StatusNotFound, "Not Found")
		return
	}
	s.rest.ServeHTTP(w, r)
}

// pythonOr — редкий край, который с Python отвечает он (тело raw возвращается в запрос).
// Без Python отвечает Go: alone.
func (s *Server) pythonOr(w http.ResponseWriter, r *http.Request, raw []byte, alone func()) {
	if s.NoPython {
		alone()
		return
	}
	if raw != nil {
		r.Body, r.ContentLength = io.NopCloser(bytes.NewReader(raw)), int64(len(raw))
	}
	s.toPython(w, r)
}

// brokenData — данные, на которых Python падал: без Python Go отвечает 500 и говорит, что не так.
func (s *Server) brokenData(w http.ResponseWriter, r *http.Request, what string, args ...any) {
	s.Log.Error("данные не по модели", append([]any{"path", r.URL.Path, "what", what}, args...)...)
	fail(w, http.StatusInternalServerError, "Данные записаны не так, как ждёт ядро: "+what)
}

func (s *Server) routes(mux *http.ServeMux) {
	mux.HandleFunc("GET /auth/me", s.me)
	mux.HandleFunc("GET /health", s.health)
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
	default:
		s.Log.Error("ручка упала", "path", r.URL.Path, "err", err)
		fail(w, http.StatusInternalServerError, "Внутренняя ошибка сервера")
	}
}

// health — жив ли сервер. Пока Python в строю, отвечает он: так видно, что живы оба.
func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	if !s.NoPython {
		s.rest.ServeHTTP(w, r)
		return
	}
	write(w, http.StatusOK, map[string]string{"status": "ok"})
}
