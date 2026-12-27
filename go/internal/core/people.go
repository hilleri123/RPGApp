package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"rpg/internal/auth"
)

// User — человек в ядре. Имя, email и Telegram — копия из auth; роли есть только здесь.
type User struct {
	ID          uuid.UUID
	Email       *string
	FullName    *string
	Tg          *string
	TelegramID  *int64
	IsAdmin     bool
	CanBeMaster bool
	IsActive    bool
	IconURL     *string
	ImgURL      *string
}

const userColumns = `id, email, full_name, tg, telegram_id, coalesce(is_admin, false), coalesce(can_be_master, false),
	coalesce(is_active, true), icon_url, img_url`

func scanUser(row pgx.Row) (User, error) {
	var u User
	err := row.Scan(&u.ID, &u.Email, &u.FullName, &u.Tg, &u.TelegramID, &u.IsAdmin, &u.CanBeMaster, &u.IsActive,
		&u.IconURL, &u.ImgURL)
	return u, err
}

func (s *Server) userByID(ctx context.Context, q querier, id uuid.UUID) (User, error) {
	u, err := scanUser(q.QueryRow(ctx, `SELECT `+userColumns+` FROM "user" WHERE id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return u, failure{status: http.StatusUnauthorized, detail: "Пользователь не найден"}
	}
	return u, err
}

// querier — пул или транзакция.
type querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

var notSignedIn = failure{status: http.StatusUnauthorized, detail: "Не авторизован"}

// Who — кто делает запрос, по кукам входа. Короткий токен кончился — вход продлевается
// по второй куке, а новые куки уходят с ответом: картинки, музыка и сокет идут мимо
// клиента, который умеет обновлять вход сам.
func (s *Server) Who(w http.ResponseWriter, r *http.Request) (User, error) {
	u, err := s.who(w, r)
	if err == nil {
		u, err = s.asTestPlayer(r, u)
	}
	if err == nil {
		noteWho(r, u.ID)
	}
	return u, err
}

func (s *Server) who(w http.ResponseWriter, r *http.Request) (User, error) {
	access := cookie(r, "access_token")
	refresh := cookie(r, "refresh_token")
	if access != "" {
		id, err := s.userID(r.Context(), access)
		if err == nil {
			return s.userByID(r.Context(), s.DB, id)
		}
		if refresh == "" {
			return User{}, notSignedIn
		}
	}
	if refresh == "" {
		return User{}, notSignedIn
	}
	renewed, err := s.renew(r.Context(), refresh)
	if err != nil {
		return User{}, err
	}
	user, err := s.mirror(r.Context(), renewed.Account, "")
	if err != nil {
		return User{}, err
	}
	s.setCookies(w, renewed)
	return user, nil
}

func cookie(r *http.Request, name string) string {
	c, err := r.Cookie(name)
	if err != nil {
		return ""
	}
	return c.Value
}

// userID проверяет короткий токен. Способ проверки выбирает не токен: у каждого ключа он один.
func (s *Server) userID(ctx context.Context, token string) (uuid.UUID, error) {
	if old, ok := s.oldToken(token, "access"); ok {
		return old, nil
	}
	subject, err := s.Keys.User(ctx, token)
	if err != nil {
		return uuid.Nil, notSignedIn
	}
	id, err := uuid.Parse(subject)
	if err != nil {
		return uuid.Nil, notSignedIn
	}
	return id, nil
}

// oldToken — вход, который ядро подписало само до появления auth.
func (s *Server) oldToken(token, kind string) (uuid.UUID, bool) {
	if s.SecretKey == "" {
		return uuid.Nil, false
	}
	var body struct {
		jwt.RegisteredClaims
		TokenType string `json:"token_type"`
		UserID    string `json:"user_id"`
	}
	_, err := jwt.ParseWithClaims(token, &body, func(*jwt.Token) (any, error) { return []byte(s.SecretKey), nil },
		jwt.WithValidMethods([]string{"HS256"}), jwt.WithExpirationRequired())
	if err != nil || body.TokenType != kind {
		return uuid.Nil, false
	}
	id, err := uuid.Parse(body.UserID)
	return id, err == nil
}

// session — вход, который выдал auth.
type session struct {
	Account      account `json:"account"`
	AccessToken  string  `json:"access_token"`
	RefreshToken string  `json:"refresh_token"`
	// PhotoURL — фото из Telegram: им встречает новичка вход через окно Telegram.
	PhotoURL string `json:"photo_url"`
}

type account struct {
	ID         string  `json:"id"`
	Name       string  `json:"name"`
	Email      *string `json:"email"`
	TelegramID *int64  `json:"telegram_id"`
	Username   *string `json:"username"`
}

func (s *Server) renew(ctx context.Context, refresh string) (session, error) {
	if old, ok := s.oldToken(refresh, "refresh"); ok {
		return s.Accounts.call(ctx, "/sessions", map[string]string{"account_id": old.String()})
	}
	return s.Accounts.call(ctx, "/sessions/continue", map[string]string{"refresh_token": refresh})
}

// mirror записывает в ядро то, что знает auth. Нового человека заводит с тем же id,
// а фото из Telegram (photo) становится его картинкой.
func (s *Server) mirror(ctx context.Context, a account, photo string) (User, error) {
	id, err := uuid.Parse(a.ID)
	if err != nil {
		return User{}, fmt.Errorf("auth прислал чужой id: %q", a.ID)
	}
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return User{}, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // после Commit ничего не делает
	if a.Username != nil && *a.Username != "" {
		// Имя в Telegram перешло к этому человеку: у прежнего его больше нет.
		if _, err := tx.Exec(ctx, `UPDATE "user" SET tg = NULL WHERE lower(tg) = lower($1) AND id <> $2`,
			*a.Username, id); err != nil {
			return User{}, err
		}
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO "user" (id, full_name, email, tg, telegram_id, is_admin, can_be_master, is_active, img_url)
		VALUES ($1, $2, $3, $4, $5, false, false, true, nullif($6, ''))
		ON CONFLICT (id) DO UPDATE SET full_name = $2, email = $3, tg = $4, telegram_id = $5`,
		id, a.Name, a.Email, a.Username, a.TelegramID, photo)
	if err != nil {
		return User{}, err
	}
	user, err := s.userByID(ctx, tx, id)
	if err != nil {
		return User{}, err
	}
	return user, tx.Commit(ctx)
}

// Accounts — ручки auth, которыми пользуется ядро.
type Accounts struct {
	URL      string
	Identity *auth.Identity
	HTTP     *http.Client
}

var authDown = failure{status: http.StatusServiceUnavailable, detail: "Вход временно не работает, попробуйте через минуту"}

// call — POST от имени ядра, в ответ — вход.
func (a *Accounts) call(ctx context.Context, path string, body any) (session, error) {
	var out session
	return out, a.do(ctx, http.MethodPost, path, body, &out)
}

// do — запрос от имени ядра. Отказ auth становится таким же ответом ядра.
func (a *Accounts) do(ctx context.Context, method, path string, body, out any) error {
	if a == nil {
		return authDown
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	for try := 1; ; try++ {
		req, err := http.NewRequestWithContext(ctx, method, a.URL+path, bytes.NewReader(raw))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		if err := a.Identity.Sign(req); err != nil {
			return authDown
		}
		resp, err := a.HTTP.Do(req)
		if err != nil {
			return authDown
		}
		answer, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			return authDown
		}
		var why struct {
			Detail string `json:"detail"`
		}
		_ = json.Unmarshal(answer, &why)
		// 401 бывает и про вход человека, и про наш токен: у auth сменился ключ.
		if try == 1 && resp.StatusCode == http.StatusUnauthorized && why.Detail == "Нужен токен сервиса" {
			a.Identity.Drop()
			continue
		}
		switch {
		case resp.StatusCode >= 500:
			return authDown
		case resp.StatusCode >= 400:
			return failure{status: resp.StatusCode, detail: why.Detail}
		}
		return json.Unmarshal(answer, out)
	}
}

// pass — запрос к auth без подписи ядра, ответ отдаётся как есть: открытый ключ и токены сервисов.
func (a *Accounts) pass(ctx context.Context, method, path string, body io.Reader, header http.Header) (int, []byte, error) {
	if a == nil {
		return 0, nil, authDown
	}
	req, err := http.NewRequestWithContext(ctx, method, a.URL+path, body)
	if err != nil {
		return 0, nil, err
	}
	for k, v := range header {
		req.Header[k] = v
	}
	resp, err := a.HTTP.Do(req)
	if err != nil {
		return 0, nil, authDown
	}
	defer resp.Body.Close()
	answer, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, nil, authDown
	}
	return resp.StatusCode, answer, nil
}

const (
	refreshMaxAge = 60 * 60 * 24 * 14
	// Кука живёт дольше самого токена: по просроченному ядро понимает, что вход пора продлить.
	accessMaxAge = 60 * 60 * 24 * 7
)

// setCookies ставит куки входа так же, как ядро на Python. По HTTPS они SameSite=None и
// Partitioned: веб-апп Telegram открывает игру во встроенном окне чужого сайта.
func (s *Server) setCookies(w http.ResponseWriter, in session) {
	for _, c := range []struct {
		name, value string
		age         int
	}{{"access_token", in.AccessToken, accessMaxAge}, {"refresh_token", in.RefreshToken, refreshMaxAge}} {
		if s.CookieSecure {
			// Старая Lax-кука лежит в другой банке и иначе перекроет новую.
			http.SetCookie(w, &http.Cookie{Name: c.name, Path: "/", MaxAge: -1, Expires: time.Unix(0, 0),
				Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode})
			http.SetCookie(w, &http.Cookie{Name: c.name, Value: c.value, Path: "/", MaxAge: c.age,
				Secure: true, HttpOnly: true, SameSite: http.SameSiteNoneMode, Partitioned: true})
			continue
		}
		http.SetCookie(w, &http.Cookie{Name: c.name, Value: c.value, Path: "/", MaxAge: c.age,
			HttpOnly: true, SameSite: http.SameSiteLaxMode})
	}
}

// publicFor — человек глазами me: у чужого нет почты и Telegram. Оригинал не меняется.
func (u *userOut) publicFor(me uuid.UUID) *userOut {
	if u == nil || u.ID == me {
		return u
	}
	o := *u
	o.Email, o.TelegramID = nil, nil
	return &o
}
