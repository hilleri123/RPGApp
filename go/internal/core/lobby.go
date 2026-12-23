package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Лобби — /lobby (app/routes/websocket/lobby.py): создание, каталог, поиск игроков, заявка
// из лобби, закрытие и сокет. Старт игры собирает ядро на Python: Go зовёт его ручкой
// POST /lobby/{id}/start, а разошлёт ответ сам.

func (s *Server) lobbyRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /lobby", s.createLobby)
	mux.HandleFunc("POST /lobby/{$}", s.createLobby)
	mux.HandleFunc("GET /lobby", s.listLobbies)
	mux.HandleFunc("GET /lobby/{$}", s.listLobbies)
	// /lobby/ws/{id} и /lobby/{id}/user_search пересекаются на /lobby/ws/user_search: второй
	// путь разбирается сам.
	mux.HandleFunc("GET /lobby/{lobby_id}/{what}", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("what") != "user_search" {
			s.toPython(w, r)
			return
		}
		s.searchLobbyUsers(w, r)
	})
	mux.HandleFunc("POST /lobby/{lobby_id}/character_application", s.lobbyApplication)
	mux.HandleFunc("DELETE /lobby/{lobby_id}", s.closeLobby)
	mux.HandleFunc("GET /lobby/ws/{lobby_id}", s.lobbySocket)
}

// modelBody — тело-модель: пустое и null FastAPI считает непришедшим.
func modelBody(raw []byte) (*Body, error) {
	if trimmed := bytes.TrimSpace(raw); len(trimmed) == 0 || isNull(trimmed) {
		return nil, failure{status: http.StatusUnprocessableEntity, problems: []problem{
			{Type: "missing", Loc: []any{"body"}, Msg: "Field required"}}}
	}
	return parseBody(raw)
}

// userDump — scheme.User(...).model_dump(mode="json") как сырой JSON.
func userDump(u User) json.RawMessage {
	raw, _ := json.Marshal(u.out())
	return raw
}

// lobbyCreateFields — что присылает клиент. Всё прочее (игроков, сценарий) умеет разобрать
// только модель на Python: такое тело уходит ей.
var lobbyCreateFields = map[string]bool{"name": true, "max_players": true}

func (s *Server) createLobby(w http.ResponseWriter, r *http.Request) {
	u, err := s.Who(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxBody))
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	b, err := modelBody(raw)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	for name := range b.fields {
		if !lobbyCreateFields[name] {
			r.Body, r.ContentLength = io.NopCloser(bytes.NewReader(raw)), int64(len(raw))
			s.toPython(w, r)
			return
		}
	}
	b.Required("name")
	name := b.Str("name", false)
	b.Required("max_players")
	maxPlayers := b.Int("max_players", 0)
	if err := b.Err(); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	id := uuid.New()
	empty := json.RawMessage("[]")
	doc := ordered{}.
		set("name", *name).
		set("created_at", pyTime(time.Now().UTC())).
		set("max_players", maxPlayers).
		with("players", empty).with("users", empty).
		set("scenario", nil).set("launched_scenario_id", nil).set("party_id", nil).
		with("session_tags", empty).set("campaign_id", nil).
		with("characters", empty).with("imported_characters", empty).with("banned_user_ids", empty).
		set("is_open", false).
		with("invited_users", empty).with("online_user_ids", empty).
		set("jitsi_room_url", "").set("jitsi_password", "").
		set("telegram_topic_id", nil).set("telegram_chat_id", nil).set("telegram_thread_id", nil).
		set("id", id).
		with("master", userDump(u))
	body, _ := json.Marshal(doc)
	ctx := r.Context()
	if err := s.Redis.Do(ctx, "JSON.SET", lobbyKey(id.String()), ".", string(body)).Err(); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	if err := s.touchLobby(ctx, id.String()); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	if s.Bot != nil {
		s.Bot.Send(map[string]any{"event": "lobby_created", "lobby_id": id.String(), "lobby_name": *name,
			"telegram_id": u.TelegramID})
	}
	write(w, http.StatusOK, json.RawMessage(body))
}

// lobbyVisibleTo — закрытое лобби видят только мастер, приглашённые и уже вошедшие.
func lobbyVisibleTo(doc ordered, user uuid.UUID) bool {
	if docBool(doc, "is_open") {
		return true
	}
	for _, id := range lobbyPeople(doc) {
		if id == user {
			return true
		}
	}
	return false
}

type lobbyPreview struct {
	ID           uuid.UUID   `json:"id"`
	Name         string      `json:"name"`
	CreatedAt    *pyStamp    `json:"created_at"`
	MaxPlayers   int         `json:"max_players"`
	ScenarioName *string     `json:"scenario_name"`
	MasterID     *uuid.UUID  `json:"master_id"`
	MasterName   string      `json:"master_name"`
	PlayerCount  int         `json:"player_count"`
	MemberIDs    []uuid.UUID `json:"member_ids"`
	IsOpen       bool        `json:"is_open"`
	IsInvited    bool        `json:"is_invited"`
}

func previewOf(doc ordered, viewer uuid.UUID) (lobbyPreview, error) {
	var lobby struct {
		ID         uuid.UUID `json:"id"`
		Name       string    `json:"name"`
		CreatedAt  *pyStamp  `json:"created_at"`
		MaxPlayers int       `json:"max_players"`
		Scenario   *struct {
			Name string `json:"name"`
		} `json:"scenario"`
		Master struct {
			ID       uuid.UUID `json:"id"`
			FullName *string   `json:"full_name"`
		} `json:"master"`
		Players []struct {
			User struct {
				ID uuid.UUID `json:"id"`
			} `json:"user"`
		} `json:"players"`
		Users []struct {
			ID uuid.UUID `json:"id"`
		} `json:"users"`
		Invited []struct {
			ID uuid.UUID `json:"id"`
		} `json:"invited_users"`
		IsOpen bool `json:"is_open"`
	}
	// Модель Lobby должна читаться: иначе Python не показал бы каталог вовсе.
	if _, err := normLobby(doc, nil); err != nil {
		return lobbyPreview{}, err
	}
	raw, _ := json.Marshal(doc)
	if err := json.Unmarshal(raw, &lobby); err != nil {
		return lobbyPreview{}, err
	}
	out := lobbyPreview{ID: lobby.ID, Name: lobby.Name, CreatedAt: lobby.CreatedAt, MaxPlayers: lobby.MaxPlayers,
		MasterID: &lobby.Master.ID, PlayerCount: len(lobby.Players), MemberIDs: []uuid.UUID{}, IsOpen: lobby.IsOpen}
	if doc.get("created_at") == nil {
		out.CreatedAt = nowStamp()
	}
	if lobby.Scenario != nil {
		out.ScenarioName = &lobby.Scenario.Name
	}
	if lobby.Master.FullName != nil {
		out.MasterName = *lobby.Master.FullName
	}
	for _, p := range lobby.Players {
		out.MemberIDs = append(out.MemberIDs, p.User.ID)
	}
	for _, u := range lobby.Users {
		out.MemberIDs = append(out.MemberIDs, u.ID)
	}
	for _, u := range lobby.Invited {
		if u.ID == viewer {
			out.IsInvited = true
		}
	}
	return out, nil
}

func (s *Server) listLobbies(w http.ResponseWriter, r *http.Request) {
	u, err := s.Who(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	out := []lobbyPreview{}
	iter := s.Redis.Scan(ctx, 0, lobbyPrefix+":*", 0).Iterator()
	for iter.Next(ctx) {
		doc, err := s.lobbyDoc(ctx, strings.TrimPrefix(iter.Val(), lobbyPrefix+":"))
		if err != nil || doc == nil {
			continue
		}
		if !lobbyVisibleTo(doc, u.ID) {
			continue
		}
		preview, err := previewOf(doc, u.ID)
		if err != nil {
			s.Log.Warn("лобби не читается", "key", iter.Val(), "err", err)
			continue
		}
		out = append(out, preview)
	}
	if err := iter.Err(); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	write(w, http.StatusOK, out)
}

// lobbyMaster — лобби есть, и спрашивает его мастер.
func (s *Server) lobbyMaster(ctx context.Context, id string, u User, notMaster string) (ordered, error) {
	doc, err := s.lobbyDoc(ctx, id)
	if err != nil {
		return nil, err
	}
	if doc == nil {
		return nil, failure{status: http.StatusNotFound, detail: "lobby not found"}
	}
	if !sameID(doc.object("master").str("id"), u.ID) {
		return nil, failure{status: http.StatusForbidden, detail: notMaster}
	}
	return doc, nil
}

type lobbyUserHit struct {
	ID          uuid.UUID `json:"id"`
	FullName    *string   `json:"full_name"`
	TG          *string   `json:"tg"`
	IconURL     *string   `json:"icon_url"`
	HasTelegram bool      `json:"has_telegram"`
}

func (s *Server) searchLobbyUsers(w http.ResponseWriter, r *http.Request) {
	u, err := s.Who(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	doc, err := s.lobbyMaster(ctx, r.PathValue("lobby_id"), u, "only lobby master can invite")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	out := []lobbyUserHit{}
	needle := strings.TrimLeft(strings.TrimFunc(r.URL.Query().Get("q"), unicode.IsSpace), "@")
	if len([]rune(needle)) < 2 {
		write(w, http.StatusOK, out)
		return
	}
	// Совпадения по email намеренно не ищем: по префиксу это перебор чужих адресов.
	escaped := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(needle)
	rows, err := s.DB.Query(ctx, `SELECT id, full_name, tg, icon_url, telegram_id IS NOT NULL FROM "user"
		WHERE is_active IS NOT false AND id <> $1
			AND (full_name ILIKE $2 ESCAPE '\' OR tg ILIKE $2 ESCAPE '\')
		ORDER BY full_name ASC NULLS LAST LIMIT 10`, u.ID, "%"+escaped+"%")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	hits, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (lobbyUserHit, error) {
		var h lobbyUserHit
		err := row.Scan(&h.ID, &h.FullName, &h.TG, &h.IconURL, &h.HasTelegram)
		return h, err
	})
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	for _, h := range hits {
		if !inList(doc, "invited_users", h.ID) {
			out = append(out, h)
		}
	}
	write(w, http.StatusOK, out)
}

// notifyClosed — всем в лобби «лобби закрыто», затем само лобби удаляется.
func (s *Server) notifyClosed(ctx context.Context, id string, doc ordered) error {
	room := s.lobbies.room(id)
	for _, member := range lobbyMembers(doc) {
		room.send(member, json.RawMessage(`{"msg_type":"lobby_closed"}`))
	}
	return s.deleteLobby(ctx, id)
}

func (s *Server) closeLobby(w http.ResponseWriter, r *http.Request) {
	u, err := s.Who(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	id := r.PathValue("lobby_id")
	unlock := lockLobby(id)
	defer unlock()
	ctx := r.Context()
	doc, err := s.lobbyMaster(ctx, id, u, "only lobby master can close lobby")
	if err == nil {
		err = s.notifyClosed(ctx, id, doc)
	}
	s.answer(w, r, map[string]string{"status": "deleted"}, err)
}

// lobbyMemberIDs — мастер, ожидающие, приглашённые и игроки (lobby_member_ids на Python).
func lobbyMemberIDs(doc ordered) map[uuid.UUID]bool {
	out := map[uuid.UUID]bool{}
	for _, id := range lobbyPeople(doc) {
		out[id] = true
	}
	return out
}

// lobbyApplication — черновик заявки под сценарий лобби (open_lobby_character_application).
// Игрок открывает его себе, мастер заказывает игроку.
func (s *Server) lobbyApplication(w http.ResponseWriter, r *http.Request) {
	u, err := s.Who(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxBody))
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	b, err := modelBody(raw)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	target, reviewer := b.UUID("user_id"), b.UUID("reviewer_id")
	if err := b.Err(); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	id := r.PathValue("lobby_id")
	doc, err := s.lobbyDoc(ctx, id)
	if err == nil && doc == nil {
		err = failure{status: http.StatusNotFound, detail: "Лобби не найдено"}
	}
	if err == nil {
		err = s.touchLobby(ctx, id)
	}
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	scenario := doc.object("scenario")
	rule := scenario.str("rule_id_str")
	if rule == "" {
		s.answer(w, r, nil, badRequest("Сначала выберите сценарий"))
		return
	}
	members := lobbyMemberIDs(doc)
	if !members[u.ID] {
		s.answer(w, r, nil, failure{status: http.StatusForbidden, detail: "Вы не в этом лобби"})
		return
	}
	master, _ := uuid.Parse(doc.object("master").str("id"))
	isMaster := master == u.ID
	player := u.ID
	if target != nil {
		player = *target
	}
	var chosen *uuid.UUID
	if isMaster {
		if !members[player] {
			s.answer(w, r, nil, badRequest("Этого игрока нет в лобби"))
			return
		}
		chosen = &u.ID
	} else {
		if player != u.ID {
			s.answer(w, r, nil, failure{status: http.StatusForbidden,
				detail: "Заявку за другого игрока может заказать только мастер"})
			return
		}
		if master != uuid.Nil {
			chosen = &master
		}
	}
	if reviewer != nil {
		chosen = reviewer
	}
	if err := s.requireMasterReviewer(ctx, chosen); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	application, err := inTx(ctx, s, func(tx pgx.Tx) (uuid.UUID, error) {
		var existing uuid.UUID
		var current *uuid.UUID
		err := tx.QueryRow(ctx, `SELECT id, reviewer_id FROM character_application
			WHERE user_id = $1 AND rule_id_str = $2 AND status = 'draft' ORDER BY updated_at DESC LIMIT 1`,
			player, rule).Scan(&existing, &current)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			id, character := uuid.New(), uuid.New()
			if _, err := tx.Exec(ctx, `INSERT INTO player_character (id, name, tags, data)
				VALUES ($1, 'Новый персонаж', $2, '{}'::json)`, character, jsonText([]string{applicationCharacterTag})); err != nil {
				return uuid.Nil, err
			}
			now := time.Now().UTC()
			_, err := tx.Exec(ctx, `INSERT INTO character_application (id, user_id, reviewer_id, rule_id_str, name,
					tags, data, status, created_at, updated_at, is_result_snapshot, player_character_id)
				VALUES ($1, $2, $3, $4, 'Новый персонаж', 'null'::json, '{}'::json, 'draft', $5, $5, false, $6)`,
				id, player, chosen, rule, now, character)
			return id, err
		case err != nil:
			return uuid.Nil, err
		}
		if chosen != nil && (current == nil || *current != *chosen) {
			_, err := tx.Exec(ctx, `UPDATE character_application SET reviewer_id = $2, updated_at = $3 WHERE id = $1`,
				existing, *chosen, time.Now().UTC())
			return existing, err
		}
		return existing, nil
	})
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	if isMaster && player != u.ID {
		lobbyName := doc.str("name")
		masterName := u.FullName
		if masterName == nil || *masterName == "" {
			masterName = u.Tg
		}
		s.tellBot([]uuid.UUID{player}, func(telegram int64) any {
			return map[string]any{"event": "application_requested", "telegram_id": telegram,
				"application_id": application.String(), "lobby_name": lobbyName, "master_name": masterName,
				"next_path": "/applications/" + application.String()}
		})
	}
	out, err := s.application(ctx, application, nil)
	s.answer(w, r, out, err)
}
