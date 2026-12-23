package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"time"
)

// Вход людей (app/routes/auth/matvei.py). Сами учётные записи и токены — в сервисе auth,
// здесь только куки и копия человека в ядре.

func (s *Server) signInRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /auth/telegram", s.signInTelegram)
	mux.HandleFunc("POST /auth/link", s.signInLink)
	mux.HandleFunc("POST /auth/login", s.signInPassword)
	mux.HandleFunc("POST /auth/refresh/token", s.refreshSignIn)
	mux.HandleFunc("POST /auth/register", s.register)
	mux.HandleFunc("POST /auth/logout", s.logout)
	mux.HandleFunc("GET /auth/keys", s.publicKeys)
	mux.HandleFunc("POST /auth/token", s.serviceToken)
}

type signedIn struct {
	User userOut `json:"user"`
}

func (s *Server) signIn(w http.ResponseWriter, r *http.Request, how map[string]string) {
	in, err := s.Accounts.call(r.Context(), "/sessions", how)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	user, err := s.mirror(r.Context(), in.Account, in.PhotoURL)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	s.setCookies(w, in)
	s.answer(w, r, signedIn{User: user.out()}, nil)
}

// oneString — тело из одного обязательного строкового поля (WebAppData, LinkAuthIn).
func oneString(r *http.Request, name string) (string, error) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxBody))
	if err != nil {
		return "", err
	}
	body, err := modelBody(raw)
	if err != nil {
		return "", err
	}
	body.Required(name)
	value := body.Str(name, false)
	if err := body.Err(); err != nil {
		return "", err
	}
	return *value, nil
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func (s *Server) signInTelegram(w http.ResponseWriter, r *http.Request) {
	data, err := oneString(r, "initData")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	s.signIn(w, r, map[string]string{"init_data": orDash(data)})
}

func (s *Server) signInLink(w http.ResponseWriter, r *http.Request) {
	token, err := oneString(r, "token")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	s.signIn(w, r, map[string]string{"link": orDash(token)})
}

// signInPassword — форма OAuth2PasswordRequestForm: пустое поле формы FastAPI считает
// непришедшим, а grant_type, если есть, должен быть "password".
func (s *Server) signInPassword(w http.ResponseWriter, r *http.Request) {
	form := formFields(w, r)
	var problems []problem
	for _, name := range []string{"username", "password"} {
		if form.Get(name) == "" {
			problems = append(problems, problem{Type: "missing", Loc: []any{"body", name}, Msg: "Field required"})
		}
	}
	if grant := form.Get("grant_type"); grant != "" && grant != "password" {
		problems = append(problems, problem{Type: "string_pattern_mismatch", Loc: []any{"body", "grant_type"},
			Msg: "String should match pattern '^password$'"})
	}
	if problems != nil {
		s.answer(w, r, nil, failure{status: http.StatusUnprocessableEntity, problems: problems})
		return
	}
	s.signIn(w, r, map[string]string{"name": form.Get("username"), "password": form.Get("password")})
}

// formFields — поля формы, обычной или multipart. Другое тело FastAPI читает как пустую форму.
func formFields(w http.ResponseWriter, r *http.Request) interface{ Get(string) string } {
	kind, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	r.Body = http.MaxBytesReader(w, r.Body, maxBody)
	switch kind {
	case "application/x-www-form-urlencoded":
		if r.ParseForm() == nil {
			return r.PostForm
		}
	case "multipart/form-data":
		if r.ParseMultipartForm(1<<20) == nil {
			return url.Values(r.MultipartForm.Value)
		}
	}
	return emptyForm{}
}

type emptyForm struct{}

func (emptyForm) Get(string) string { return "" }

func (s *Server) refreshSignIn(w http.ResponseWriter, r *http.Request) {
	refresh := cookie(r, "refresh_token")
	if refresh == "" {
		s.answer(w, r, nil, notSignedIn)
		return
	}
	in, err := s.renew(r.Context(), refresh)
	if err == nil {
		_, err = s.mirror(r.Context(), in.Account, "")
	}
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	s.setCookies(w, in)
	s.answer(w, r, map[string]bool{"ok": true}, nil)
}

func (s *Server) register(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxBody))
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	body, err := modelBody(raw)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	email := body.Email("email")
	fullName := body.Str("full_name", true)
	body.Required("password")
	password := body.Str("password", false)
	if err := body.Err(); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	if fullName == nil || *fullName == "" {
		s.answer(w, r, nil, failure{status: http.StatusUnprocessableEntity, detail: "Нужно имя"})
		return
	}
	var made account
	err = s.Accounts.do(r.Context(), http.MethodPost, "/accounts",
		map[string]any{"name": *fullName, "email": email, "password": *password}, &made)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	user, err := s.mirror(r.Context(), made, "")
	s.answer(w, r, user.out(), err)
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	s.clearCookies(w)
	if refresh := cookie(r, "refresh_token"); refresh != "" {
		// Куки стёрты в любом случае, а вход закончится по сроку.
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		_, _ = s.Accounts.call(ctx, "/sessions/end", map[string]string{"refresh_token": refresh})
		cancel()
	}
	s.answer(w, r, map[string]bool{"ok": true}, nil)
}

// publicKeys — открытый ключ auth: им проверяет пропуска сервис стола на другом сервере.
func (s *Server) publicKeys(w http.ResponseWriter, r *http.Request) {
	status, body, err := s.Accounts.pass(r.Context(), http.MethodGet, "/.well-known/jwks.json", nil, nil)
	s.passOn(w, r, status, body, err, false)
}

// serviceToken — токен для сервиса (client_credentials). Отсюда его берут и те, кто живёт вне сервера.
func (s *Server) serviceToken(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxBody))
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	header := http.Header{}
	for _, k := range []string{"Authorization", "Content-Type"} {
		if v := r.Header.Get(k); v != "" {
			header.Set(k, v)
		}
	}
	status, body, err := s.Accounts.pass(r.Context(), http.MethodPost, "/oauth/token", bytes.NewReader(raw), header)
	s.passOn(w, r, status, body, err, true)
}

// passOn отдаёт ответ auth как JSON с тем же статусом.
func (s *Server) passOn(w http.ResponseWriter, r *http.Request, status int, body []byte, err error, noStore bool) {
	if err == nil && !json.Valid(body) {
		err = errors.New("auth ответил не JSON")
	}
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	var compact bytes.Buffer
	_ = json.Compact(&compact, bytes.TrimSpace(body))
	if noStore {
		w.Header().Set("Cache-Control", "no-store")
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(compact.Bytes())
}

// clearCookies стирает куки входа так же, как ядро на Python: и обычную, и ту, что для окна Telegram.
func (s *Server) clearCookies(w http.ResponseWriter) {
	for _, name := range []string{"access_token", "refresh_token"} {
		http.SetCookie(w, &http.Cookie{Name: name, Path: "/", MaxAge: -1, Expires: time.Unix(0, 0),
			Secure: s.CookieSecure, HttpOnly: true, SameSite: http.SameSiteLaxMode})
		if s.CookieSecure {
			http.SetCookie(w, &http.Cookie{Name: name, Path: "/", MaxAge: -1, Expires: time.Unix(0, 0),
				Secure: true, HttpOnly: true, SameSite: http.SameSiteNoneMode, Partitioned: true})
		}
	}
}
