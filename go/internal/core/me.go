package core

import (
	"net/http"
	"net/url"

	"github.com/google/uuid"
)

// userOut — человек в ответах ядра (scheme.User на Python).
type userOut struct {
	Email       *string   `json:"email"`
	FullName    *string   `json:"full_name"`
	ID          uuid.UUID `json:"id"`
	IsAdmin     bool      `json:"is_admin"`
	CanBeMaster bool      `json:"can_be_master"`
	IsActive    bool      `json:"is_active"`
	TelegramID  *int64    `json:"telegram_id"`
	IconURL     *string   `json:"icon_url"`
	ImgURL      *string   `json:"img_url"`
}

func (u User) out() userOut {
	return userOut{
		Email: u.Email, FullName: u.FullName, ID: u.ID, IsAdmin: u.IsAdmin, CanBeMaster: u.CanBeMaster,
		IsActive: u.IsActive, TelegramID: u.TelegramID, IconURL: httpURL(u.IconURL), ImgURL: httpURL(u.ImgURL),
	}
}

// httpURL пишет адрес так, как его пишет HttpUrl на Python: у голого адреса сайта — косая черта в конце.
func httpURL(raw *string) *string {
	if raw == nil {
		return nil
	}
	u, err := url.Parse(*raw)
	if err != nil || u.Host == "" || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return raw
	}
	out := *raw + "/"
	return &out
}

func (s *Server) me(w http.ResponseWriter, r *http.Request) {
	user, err := s.Who(w, r)
	s.answer(w, r, user.out(), err)
}
