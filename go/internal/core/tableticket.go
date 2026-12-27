package core

import (
	"errors"
	"net/http"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Пропуск мастера к сервису стола (app/routes/table_session.py): браузер ходит в сервис сам,
// с пропуском в одну комнату. Подписывает его auth.

func (s *Server) tableTicketRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /sessions/{session_id}/table/ticket", s.sessionTableTicket)
	mux.HandleFunc("POST /lobbies/{lobby_id}/table/ticket", s.lobbyTableTicket)
}

type tableTicket struct {
	URL       string `json:"url"`
	Token     string `json:"token"`
	ExpiresIn int    `json:"expires_in"`
}

func (s *Server) ticketFor(r *http.Request, u User, room string, keep bool) (tableTicket, error) {
	out := tableTicket{URL: s.TablePublicURL}
	err := s.Accounts.do(r.Context(), http.MethodPost, "/tickets",
		map[string]any{"account_id": u.ID.String(), "room": room, "keep": keep}, &out)
	out.URL = s.TablePublicURL
	return out, err
}

func (s *Server) sessionTableTicket(w http.ResponseWriter, r *http.Request) {
	u, err := s.master(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	id, err := PathID(r, "session_id")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	var master *uuid.UUID
	var active *bool
	var test bool
	err = s.DB.QueryRow(r.Context(), `SELECT master_id, is_active, is_test FROM game_session WHERE id = $1`, id).Scan(&master, &active, &test)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		err = failure{status: http.StatusNotFound, detail: "Сессия не найдена"}
	case err != nil:
	case (master == nil || *master != u.ID) && !u.IsAdmin:
		err = failure{status: http.StatusForbidden, detail: "Только мастер этой сессии"}
	case active == nil || !*active:
		err = failure{status: http.StatusConflict, detail: "Игра закончена"}
	case test:
		err = testNoMeetings
	}
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ticket, err := s.ticketFor(r, u, "session:"+id.String(), true)
	s.answer(w, r, ticket, err)
}

func (s *Server) lobbyTableTicket(w http.ResponseWriter, r *http.Request) {
	u, err := s.master(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	id, err := PathID(r, "lobby_id")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	doc, err := s.lobbyDoc(r.Context(), id.String())
	switch {
	case err != nil:
	case doc == nil:
		err = failure{status: http.StatusNotFound, detail: "Лобби не найдено"}
	case !sameID(doc.object("master").str("id"), u.ID):
		err = failure{status: http.StatusForbidden, detail: "Только мастер лобби"}
	}
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ticket, err := s.ticketFor(r, u, "lobby:"+id.String(), false)
	s.answer(w, r, ticket, err)
}
