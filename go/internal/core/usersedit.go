package core

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/google/uuid"
)

// Правка людей (app/routes/user/router.py). Имя, email и Telegram хранит auth: их правка
// идёт туда, а ядро записывает копию из ответа. Роли и картинки есть только в ядре.

func (s *Server) userEditRoutes(mux *http.ServeMux) {
	mux.HandleFunc("PUT /users/me", s.updateMe)
	mux.HandleFunc("PATCH /users/{user_id}", s.adminUpdateUser)
}

// userWithGroups — ответ PUT /users/me (scheme.UserWithGroups): группы там всегда пустые.
type userWithGroups struct {
	userOut
	MasterGroups []masterGroupOut `json:"master_groups"`
}

// column — поле пользователя в ядре и его новое значение.
type column struct {
	name  string
	value any
}

// strictBool — bool у pydantic без null: null — ошибка, отсутствие — nil.
func (b *Body) strictBool(name string) *bool {
	if raw, ok := b.fields[name]; ok && isNull(raw) {
		b.bad(name, "bool_type", "Input should be a valid boolean")
		return nil
	}
	return b.LaxBool(name)
}

// accountChange — поля auth из тела, в порядке _IN_AUTH на Python. Присланный null тоже уходит.
func accountChange(b *Body, name, email *string, telegram *int) map[string]any {
	out := map[string]any{}
	if b.Has("full_name") {
		out["name"] = name
	}
	if b.Has("email") {
		out["email"] = email
	}
	if b.Has("telegram_id") {
		out["telegram_id"] = telegram
	}
	return out
}

func (s *Server) updateMe(w http.ResponseWriter, r *http.Request) {
	me, err := s.Who(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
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
	icon, img := body.URL("icon_url"), body.URL("img_url")
	newPassword := body.Str("new_password", true)
	oldPassword := body.Str("old_password", true)
	if err := body.Err(); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	change := accountChange(body, fullName, email, nil)
	if newPassword != nil && *newPassword != "" {
		change["password"] = *newPassword
		change["old_password"] = oldPassword
		change["keep_refresh"] = cookie(r, "refresh_token")
	}
	if len(change) > 0 {
		var changed account
		err := s.Accounts.do(r.Context(), http.MethodPatch, "/accounts/"+me.ID.String(), change, &changed)
		var f failure
		if errors.As(err, &f) && f.status == http.StatusUnauthorized {
			// Не 401: иначе клиент решит, что кончился вход.
			err = failure{status: http.StatusBadRequest, detail: "Неверный текущий пароль."}
		}
		if err == nil {
			_, err = s.mirror(r.Context(), changed, "")
		}
		if err != nil {
			s.answer(w, r, nil, err)
			return
		}
	}
	var cols []column
	if body.Has("icon_url") {
		cols = append(cols, column{"icon_url", icon})
	}
	if body.Has("img_url") {
		cols = append(cols, column{"img_url", img})
	}
	user, err := s.setUserColumns(r.Context(), me.ID, cols)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	s.answer(w, r, userWithGroups{userOut: user.out(), MasterGroups: []masterGroupOut{}}, nil)
}

func (s *Server) adminUpdateUser(w http.ResponseWriter, r *http.Request) {
	boss, err := s.admin(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	id, idErr := PathID(r, "user_id")
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxBody))
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	body, bodyErr := modelBody(raw)
	var (
		email, fullName, icon, img, newPassword *string
		telegram                                *int
		isAdmin, canBeMaster, isActive          *bool
	)
	if bodyErr == nil {
		email = body.Email("email")
		fullName = body.Str("full_name", true)
		body.UUID("id")
		isAdmin = body.strictBool("is_admin")
		canBeMaster = body.strictBool("can_be_master")
		isActive = body.strictBool("is_active")
		telegram = body.IntOrNil("telegram_id")
		icon, img = body.URL("icon_url"), body.URL("img_url")
		newPassword = body.Str("new_password", true)
		body.Str("old_password", true)
		bodyErr = body.Err()
	}
	if err := mergeProblems(idErr, bodyErr); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	var exists bool
	if err := s.DB.QueryRow(r.Context(), `SELECT EXISTS (SELECT 1 FROM "user" WHERE id = $1)`, id).Scan(&exists); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	if !exists {
		s.answer(w, r, nil, userNotFound)
		return
	}
	// Иначе последний администратор может случайно разжаловать сам себя и потерять доступ.
	if id == boss.ID && isAdmin != nil && !*isAdmin {
		s.answer(w, r, nil, failure{status: http.StatusBadRequest, detail: "Нельзя снять права администратора с самого себя"})
		return
	}
	change := accountChange(body, fullName, email, telegram)
	if newPassword != nil && *newPassword != "" {
		change["password"] = *newPassword
		change["reset"] = true
	}
	if len(change) > 0 {
		var changed account
		err := s.Accounts.do(r.Context(), http.MethodPatch, "/accounts/"+id.String(), change, &changed)
		if err == nil {
			_, err = s.mirror(r.Context(), changed, "")
		}
		if err != nil {
			s.answer(w, r, nil, err)
			return
		}
	}
	var cols []column
	for _, c := range []struct {
		name  string
		value any
	}{{"is_admin", isAdmin}, {"can_be_master", canBeMaster}, {"is_active", isActive}, {"icon_url", icon}, {"img_url", img}} {
		if body.Has(c.name) {
			cols = append(cols, column{c.name, c.value})
		}
	}
	user, err := s.setUserColumns(r.Context(), id, cols)
	s.answer(w, r, user.out(), err)
}

// setUserColumns пишет поля ядра и отдаёт человека, каким он стал.
func (s *Server) setUserColumns(ctx context.Context, id uuid.UUID, cols []column) (User, error) {
	if len(cols) > 0 {
		set := make([]string, len(cols))
		args := []any{id}
		for i, c := range cols {
			set[i] = fmt.Sprintf("%s = $%d", c.name, i+2)
			args = append(args, c.value)
		}
		if _, err := s.DB.Exec(ctx, `UPDATE "user" SET `+strings.Join(set, ", ")+` WHERE id = $1`, args...); err != nil {
			return User{}, err
		}
	}
	return s.userByID(ctx, s.DB, id)
}
