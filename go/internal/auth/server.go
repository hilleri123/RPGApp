// Package auth — общий вход: учётные записи, входы людей и токены сервисов.
//
// Наружу сервис не смотрит. Люди входят через ядро, оно же ставит куки. Остальные
// сервисы проверяют токены открытым ключом и сюда за этим не ходят.
package auth

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

const (
	userTokenLife    = time.Hour
	serviceTokenLife = time.Hour
	ticketLife       = 15 * time.Minute
	maxBody          = 4 << 20
)

// Client — сервис, которому выдаются токены.
type Client struct {
	Secret string
	Scopes []string
}

type Server struct {
	Store    *Store
	Signer   *Signer
	Clients  map[string]Client
	BotToken string
	Log      *slog.Logger
	// Now подменяют тесты.
	Now func() time.Time
}

type failure struct {
	status int
	text   string
}

func (f failure) Error() string { return f.text }

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		if err := s.Store.db.Ping(r.Context()); err != nil {
			http.Error(w, "нет базы", http.StatusServiceUnavailable)
			return
		}
		reply(w, http.StatusOK, map[string]bool{"ok": true})
	})
	mux.HandleFunc("GET /.well-known/jwks.json", func(w http.ResponseWriter, _ *http.Request) {
		keys, err := s.Signer.jwks()
		if err != nil {
			s.fail(w, err)
			return
		}
		reply(w, http.StatusOK, keys)
	})
	mux.HandleFunc("POST /oauth/token", s.serviceToken)

	mux.HandleFunc("POST /accounts", s.guarded("accounts", s.register))
	mux.HandleFunc("POST /accounts/import", s.guarded("accounts", s.importAccounts))
	mux.HandleFunc("PATCH /accounts/{id}", s.guarded("accounts", s.change))
	mux.HandleFunc("POST /sessions", s.guarded("accounts", s.startSession))
	mux.HandleFunc("POST /sessions/continue", s.guarded("accounts", s.continueSession))
	mux.HandleFunc("POST /sessions/end", s.guarded("accounts", s.endSession))
	mux.HandleFunc("POST /tickets", s.guarded("accounts", s.ticket))
	mux.HandleFunc("POST /links", s.guarded("links", s.createLink))
	return mux
}

func reply(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func (s *Server) fail(w http.ResponseWriter, err error) {
	var known failure
	status := http.StatusInternalServerError
	text := "Внутренняя ошибка"
	switch {
	case errors.As(err, &known):
		status, text = known.status, known.text
	case errors.Is(err, ErrPassword):
		status, text = http.StatusUnauthorized, "Неверное имя или пароль"
	case errors.Is(err, ErrNotFound):
		status, text = http.StatusNotFound, "Не найдено"
	case errors.Is(err, ErrTaken):
		status, text = http.StatusConflict, strings.TrimPrefix(err.Error(), ErrTaken.Error()+": ")
	default:
		s.Log.Error("запрос не выполнен", "err", err)
	}
	reply(w, status, map[string]string{"detail": text})
}

// guarded пускает только сервис с нужным правом.
func (s *Server) guarded(scope string, next func(*http.Request) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		raw, found := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		scopes, err := s.Signer.service(raw)
		if !found || err != nil {
			s.fail(w, failure{http.StatusUnauthorized, "Нужен токен сервиса"})
			return
		}
		if !slices.Contains(scopes, scope) {
			s.fail(w, failure{http.StatusForbidden, "У сервиса нет права " + scope})
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxBody)
		body, err := next(r)
		if err != nil {
			s.fail(w, err)
			return
		}
		reply(w, http.StatusOK, body)
	}
}

func read(r *http.Request, into any) error {
	if err := json.NewDecoder(r.Body).Decode(into); err != nil {
		return failure{http.StatusUnprocessableEntity, "Не разобрать запрос"}
	}
	return nil
}

// serviceToken — client_credentials из OAuth 2: имя и секрет меняются на короткий токен.
func (s *Server) serviceToken(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	id, secret, ok := r.BasicAuth()
	if !ok {
		id, secret = r.PostFormValue("client_id"), r.PostFormValue("client_secret")
	}
	if r.PostFormValue("grant_type") != "client_credentials" {
		reply(w, http.StatusBadRequest, map[string]string{"error": "unsupported_grant_type"})
		return
	}
	client, known := s.Clients[id]
	// Хеши одной длины: сравнение не выдаёт длину секрета.
	want, got := sha256.Sum256([]byte(client.Secret)), sha256.Sum256([]byte(secret))
	if !known || client.Secret == "" || subtle.ConstantTimeCompare(want[:], got[:]) != 1 {
		s.Log.Warn("сервис не узнан", "client", id)
		reply(w, http.StatusUnauthorized, map[string]string{"error": "invalid_client"})
		return
	}
	scope := strings.Join(client.Scopes, " ")
	token, err := s.Signer.sign(Claims{
		RegisteredClaims: jwt.RegisteredClaims{Subject: "service:" + id}, Kind: "service", Scope: scope,
	}, serviceTokenLife, s.Now())
	if err != nil {
		s.fail(w, err)
		return
	}
	reply(w, http.StatusOK, map[string]any{
		"access_token": token, "token_type": "Bearer", "expires_in": int(serviceTokenLife.Seconds()), "scope": scope,
	})
}

func name(value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" || len(value) > 400 {
		return "", failure{http.StatusUnprocessableEntity, "Нужно имя не длиннее 100 букв"}
	}
	return value, nil
}

func password(value string) error {
	// bcrypt не различает ничего после 72-го байта.
	if value == "" || len(value) > 72 {
		return failure{http.StatusUnprocessableEntity, "Пароль — от 1 до 72 байт (русская буква занимает два)"}
	}
	return nil
}

func (s *Server) register(r *http.Request) (any, error) {
	var in struct {
		Name     string  `json:"name"`
		Email    *string `json:"email"`
		Password string  `json:"password"`
	}
	if err := read(r, &in); err != nil {
		return nil, err
	}
	// Имя не обрезаем: по нему входят, и оно должно совпасть с тем, что ввели.
	if _, err := name(in.Name); err != nil {
		return nil, err
	}
	if err := password(in.Password); err != nil {
		return nil, err
	}
	return s.Store.Register(r.Context(), in.Name, in.Email, in.Password)
}

func (s *Server) importAccounts(r *http.Request) (any, error) {
	var in struct {
		Accounts []Imported `json:"accounts"`
	}
	if err := read(r, &in); err != nil {
		return nil, err
	}
	added, skipped, err := s.Store.Import(r.Context(), in.Accounts)
	if len(skipped) > 0 {
		s.Log.Warn("часть учётных записей не перенесена: совпали email, Telegram или имя в Telegram", "id", skipped)
	}
	return map[string]any{"added": added, "skipped": len(skipped)}, err
}

var uuidLike = regexp.MustCompile(`^[0-9a-fA-F-]{36}$`)

func (s *Server) change(r *http.Request) (any, error) {
	var in Change
	if err := read(r, &in); err != nil {
		return nil, err
	}
	id := r.PathValue("id")
	if !uuidLike.MatchString(id) {
		return nil, ErrNotFound
	}
	if in.Name != nil {
		if _, err := name(*in.Name); err != nil {
			return nil, err
		}
	}
	if in.Password != nil {
		if err := password(*in.Password); err != nil {
			return nil, err
		}
	}
	return s.Store.Change(r.Context(), id, in)
}

type session struct {
	Account          Account   `json:"account"`
	Created          bool      `json:"created"`
	PhotoURL         string    `json:"photo_url,omitempty"`
	AccessToken      string    `json:"access_token"`
	AccessExpiresAt  time.Time `json:"access_expires_at"`
	RefreshToken     string    `json:"refresh_token"`
	RefreshExpiresAt time.Time `json:"refresh_expires_at"`
}

func (s *Server) access(out *session) (err error) {
	now := s.Now()
	out.AccessExpiresAt = now.Add(userTokenLife)
	out.AccessToken, err = s.Signer.sign(Claims{
		RegisteredClaims: jwt.RegisteredClaims{Subject: out.Account.ID}, Kind: "user", Name: out.Account.Name,
	}, userTokenLife, now)
	return err
}

// startSession впускает человека одним из способов: пароль, Telegram, одноразовая ссылка.
// account_id — для тех, кто вошёл до появления этого сервиса: их старый токен проверило ядро.
func (s *Server) startSession(r *http.Request) (any, error) {
	var in struct {
		Name      string `json:"name"`
		Password  string `json:"password"`
		InitData  string `json:"init_data"`
		Link      string `json:"link"`
		AccountID string `json:"account_id"`
	}
	if err := read(r, &in); err != nil {
		return nil, err
	}
	ctx := r.Context()
	var out session
	var err error
	switch {
	case in.InitData != "":
		person, bad := verifyInitData(in.InitData, s.BotToken, s.Now())
		if bad != nil {
			return nil, failure{http.StatusBadRequest, "Не удалось войти: " + bad.Error()}
		}
		out.Account, out.Created, err = s.Store.ByTelegram(ctx, person)
		out.PhotoURL = person.PhotoURL
	case in.Link != "":
		var person Person
		if person, err = s.Store.UseLink(ctx, in.Link); errors.Is(err, ErrNotFound) {
			return nil, failure{http.StatusUnauthorized, "Ссылка устарела"}
		} else if err == nil {
			out.Account, out.Created, err = s.Store.ByTelegram(ctx, person)
		}
	case uuidLike.MatchString(in.AccountID):
		out.Account, err = s.Store.Account(ctx, in.AccountID)
	default:
		out.Account, err = s.Store.ByPassword(ctx, in.Name, in.Password)
	}
	if err != nil {
		return nil, err
	}
	if out.RefreshToken, out.RefreshExpiresAt, err = s.Store.StartSession(ctx, out.Account.ID); err != nil {
		return nil, err
	}
	return out, s.access(&out)
}

type refreshIn struct {
	RefreshToken string `json:"refresh_token"`
}

func (s *Server) continueSession(r *http.Request) (any, error) {
	var in refreshIn
	if err := read(r, &in); err != nil {
		return nil, err
	}
	account, expires, err := s.Store.ContinueSession(r.Context(), in.RefreshToken)
	if errors.Is(err, ErrNotFound) {
		return nil, failure{http.StatusUnauthorized, "Вход закончился, войдите снова"}
	} else if err != nil {
		return nil, err
	}
	out := session{Account: account, RefreshToken: in.RefreshToken, RefreshExpiresAt: expires}
	return out, s.access(&out)
}

func (s *Server) endSession(r *http.Request) (any, error) {
	var in refreshIn
	if err := read(r, &in); err != nil {
		return nil, err
	}
	return map[string]bool{"ok": true}, s.Store.EndSession(r.Context(), in.RefreshToken)
}

// ticket — пропуск мастера к столу. Чей это стол, проверило ядро.
func (s *Server) ticket(r *http.Request) (any, error) {
	var in struct {
		AccountID string `json:"account_id"`
		Room      string `json:"room"`
		Keep      bool   `json:"keep"`
	}
	if err := read(r, &in); err != nil {
		return nil, err
	}
	if !uuidLike.MatchString(in.AccountID) || in.Room == "" || len(in.Room) > 200 {
		return nil, failure{http.StatusUnprocessableEntity, "Нужны человек и комната"}
	}
	token, err := s.Signer.sign(Claims{
		RegisteredClaims: jwt.RegisteredClaims{Subject: in.AccountID, Audience: jwt.ClaimStrings{TableAudience}},
		Kind:             "table", Room: in.Room, Keep: in.Keep,
	}, ticketLife, s.Now())
	return map[string]any{"token": token, "expires_in": int(ticketLife.Seconds())}, err
}

func (s *Server) createLink(r *http.Request) (any, error) {
	var person Person
	if err := read(r, &person); err != nil {
		return nil, err
	}
	if person.ID == 0 {
		return nil, failure{http.StatusUnprocessableEntity, "Нужен id в Telegram"}
	}
	token, err := s.Store.CreateLink(context.WithoutCancel(r.Context()), person)
	return map[string]string{"token": token}, err
}
