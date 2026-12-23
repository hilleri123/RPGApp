package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Старт игры из лобби (lobby_manager.start_session, start_from_lobby) и из кампании
// (app/routes/campaigns.py: start-session, continue; campaign_service.create_campaign_session).

func (s *Server) gameStartRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /campaigns/{campaign_id}/start-session", s.startCampaignSession)
	mux.HandleFunc("POST /campaigns/{campaign_id}/continue", s.continueCampaign)
}

// campaignForStart — кампания со списком её заготовок по порядку.
type campaignForStart struct {
	ID        uuid.UUID
	Name      string
	Master    uuid.UUID
	Step      int
	Carryover json.RawMessage
	Launched  *uuid.UUID
	Preps     []uuid.UUID
}

func loadCampaignForStart(ctx context.Context, q querier, id uuid.UUID) (*campaignForStart, error) {
	c := &campaignForStart{ID: id}
	var carry *string
	err := q.QueryRow(ctx, `SELECT name, master_id, current_step_index, carryover_state::text, launched_scenario_id
		FROM campaign WHERE id = $1`, id).Scan(&c.Name, &c.Master, &c.Step, &carry, &c.Launched)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if carry != nil && rawTruthy(json.RawMessage(*carry)) {
		c.Carryover = json.RawMessage(*carry)
	}
	rows, err := q.Query(ctx, `SELECT scenario_id FROM campaign_scenario WHERE campaign_id = $1 ORDER BY order_num, ctid`, id)
	if err != nil {
		return nil, err
	}
	c.Preps, err = pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	return c, err
}

// startCampaign — create_campaign_session: подход к копии кампании или её первый запуск.
func (s *Server) startCampaign(ctx context.Context, c *campaignForStart, lobby gameLobby, step *int) (uuid.UUID, error) {
	idx := c.Step
	if step != nil {
		idx = *step
	}
	if idx < 0 || idx >= len(c.Preps) {
		return uuid.Nil, startRefusal(fmt.Sprintf("campaign step out of range: %d", idx))
	}
	meta := campaignMeta{ID: c.ID, Step: idx, Name: c.Name, Total: len(c.Preps)}
	if c.Launched != nil {
		return s.startGame(ctx, startPlan{lobby: lobby, launched: c.Launched, campaign: &meta})
	}
	if c.Step > 0 {
		meta.Carryover = c.Carryover
	}
	prep := c.Preps[idx]
	session, err := s.startGame(ctx, startPlan{lobby: lobby, prep: prep, campaign: &meta})
	if err != nil {
		return session, err
	}
	_, err = s.DB.Exec(ctx, `UPDATE campaign SET prep_scenario_id = $2,
		launched_scenario_id = (SELECT launched_scenario_id FROM game_session WHERE id = $3) WHERE id = $1`, c.ID, prep, session)
	return session, err
}

func sessionRedirect(session uuid.UUID) json.RawMessage {
	raw, _ := json.Marshal(ordered{}.set("msg_type", "session_started").set("session_id", session))
	return raw
}

var startFailed = lobbyErrorJSON("start_session_failed",
	"Не удалось запустить сессию. Проверьте готовность игроков и выбор сценария.")

// startLobby — старт игры из лобби: то, что разослать всем, или ошибка мастеру.
func (s *Server) startLobby(ctx context.Context, id string, u User) (message, refusal json.RawMessage, err error) {
	doc, err := s.lobbyDoc(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	if doc == nil {
		return nil, startFailed, nil
	}
	raw, _ := json.Marshal(doc)
	var lobby gameLobby
	if err := json.Unmarshal(raw, &lobby); err != nil {
		return nil, nil, errLobbyBroken
	}
	session, ok, err := s.startFromLobby(ctx, lobby)
	var no startRefusal
	if errors.As(err, &no) {
		msg, code := string(no), "start_session_failed"
		if strings.Contains(msg, "already has active approach") {
			code = "concurrent_approach"
			parts := strings.Fields(msg)
			msg = "У этого запущенного сценария уже есть активный подход. " +
				"Завершите сессию " + parts[len(parts)-1] + " или выберите другой сценарий."
		}
		return nil, lobbyErrorJSON(code, msg), nil
	}
	if err != nil {
		return nil, nil, err
	}
	if !ok {
		return nil, startFailed, nil
	}
	s.tellSessionStarted(lobby, u.ID, session)
	return sessionRedirect(session), nil, nil
}

// startFromLobby — проверки готовности и старт. ok=false — игроки не готовы или кампании нет.
func (s *Server) startFromLobby(ctx context.Context, lobby gameLobby) (uuid.UUID, bool, error) {
	if len(lobby.Players) == 0 {
		return uuid.Nil, false, nil
	}
	ready := func(needHero bool) bool {
		for _, p := range lobby.Players {
			if (needHero && p.CharacterID == nil) || p.IsReady == nil || !*p.IsReady {
				return false
			}
		}
		return true
	}
	if lobby.CampaignID != nil {
		c, err := loadCampaignForStart(ctx, s.DB, *lobby.CampaignID)
		if err != nil || c == nil {
			return uuid.Nil, false, err
		}
		carried := c.Carryover != nil && c.Step > 0
		if !ready(!carried) {
			return uuid.Nil, false, nil
		}
		session, err := s.startCampaign(ctx, c, lobby, nil)
		return session, err == nil, err
	}
	if !ready(true) {
		return uuid.Nil, false, nil
	}
	chosen := map[uuid.UUID]bool{}
	for _, p := range lobby.Players {
		if chosen[*p.CharacterID] {
			return uuid.Nil, false, nil
		}
		chosen[*p.CharacterID] = true
	}
	plan := startPlan{lobby: lobby, launched: lobby.LaunchedScenarioID, party: lobby.PartyID}
	if plan.launched == nil {
		if lobby.Scenario == nil || lobby.Scenario.ID == nil {
			return uuid.Nil, false, startRefusal("lobby has no selected scenario")
		}
		plan.prep = *lobby.Scenario.ID
	}
	session, err := s.startGame(ctx, plan)
	return session, err == nil, err
}

// tellSessionStarted — игрокам в Telegram и в тему группы: игра началась (schedule_session_started).
func (s *Server) tellSessionStarted(lobby gameLobby, master, session uuid.UUID) {
	var users []uuid.UUID
	for _, p := range lobby.Players {
		if p.User.ID != uuid.Nil && p.User.ID != master {
			users = append(users, p.User.ID)
		}
	}
	var scenario *string
	if lobby.Scenario != nil {
		scenario = lobby.Scenario.Name
	}
	s.tellBot(users, func(telegram int64) any {
		return ordered{}.set("event", "session_started").set("telegram_id", telegram).set("session_id", session).
			set("lobby_name", lobby.Name).set("scenario_name", scenario).set("next_path", "/session/"+session.String())
	})
	if lobby.TelegramTopicID != nil && *lobby.TelegramTopicID != 0 && s.Bot != nil {
		s.Bot.Send(ordered{}.set("event", "session_started_topic").set("topic_id", *lobby.TelegramTopicID).
			set("session_id", session).set("lobby_name", lobby.Name).set("scenario_name", scenario))
	}
}

// ownCampaign — кампания этого мастера; чужая — как несуществующая.
func (s *Server) ownCampaign(ctx context.Context, id, master uuid.UUID) (*campaignForStart, error) {
	c, err := loadCampaignForStart(ctx, s.DB, id)
	if err != nil {
		return nil, err
	}
	if c == nil || c.Master != master {
		return nil, campaignNotFound
	}
	return c, nil
}

func campaignLobby(name string, master uuid.UUID, campaign uuid.UUID) gameLobby {
	var l gameLobby
	l.Name, l.Master.ID, l.CampaignID = name, master, &campaign
	return l
}

func (s *Server) answerStart(w http.ResponseWriter, r *http.Request, session uuid.UUID, err error) {
	var no startRefusal
	if errors.As(err, &no) {
		err = failure{status: http.StatusBadRequest, detail: string(no)}
	}
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(append(sessionRedirect(session), '\n'))
}

func (s *Server) startCampaignSession(w http.ResponseWriter, r *http.Request) {
	u, err := s.master(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	id, idErr := PathID(r, "campaign_id")
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxBody))
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	b, err := modelBody(raw)
	if err != nil {
		s.answer(w, r, nil, mergeProblems(idErr, err))
		return
	}
	lobbyID := b.Str("lobby_id", true)
	step := b.IntOrNil("step_index")
	if err := mergeProblems(idErr, b.Err()); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	c, err := s.ownCampaign(ctx, id, u.ID)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	lobby := campaignLobby(c.Name, u.ID, c.ID)
	if lobbyID != nil && *lobbyID != "" {
		doc, err := s.lobbyDoc(ctx, *lobbyID)
		if err != nil {
			s.answer(w, r, nil, err)
			return
		}
		if doc == nil {
			s.answer(w, r, nil, failure{status: http.StatusNotFound, detail: "Lobby not found"})
			return
		}
		docRaw, _ := json.Marshal(doc)
		var found gameLobby
		if json.Unmarshal(docRaw, &found) != nil {
			r.Body, r.ContentLength = io.NopCloser(bytes.NewReader(raw)), int64(len(raw))
			s.toPython(w, r)
			return
		}
		if found.Master.ID != u.ID {
			s.answer(w, r, nil, failure{status: http.StatusForbidden, detail: "Not lobby master"})
			return
		}
		lobby = found
	}
	session, err := s.startCampaign(ctx, c, lobby, step)
	s.answerStart(w, r, session, err)
}

func (s *Server) continueCampaign(w http.ResponseWriter, r *http.Request) {
	u, err := s.master(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	id, err := PathID(r, "campaign_id")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	c, err := s.ownCampaign(ctx, id, u.ID)
	if err == nil && c.Carryover == nil {
		err = failure{status: http.StatusBadRequest, detail: "No carryover saved yet"}
	}
	if err == nil && c.Step >= len(c.Preps) {
		err = failure{status: http.StatusBadRequest, detail: "Campaign has no next scenario"}
	}
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	var carry struct {
		Users      []string `json:"player_user_ids"`
		Characters map[string]struct {
			ID any `json:"id"`
		} `json:"characters_by_user"`
	}
	_ = json.Unmarshal(c.Carryover, &carry)
	var ids []uuid.UUID
	for _, raw := range carry.Users {
		if id, err := uuid.Parse(raw); err == nil {
			ids = append(ids, id)
		}
	}
	lobby := campaignLobby(fmt.Sprintf("%s — шаг %d", c.Name, c.Step+1), u.ID, c.ID)
	if len(ids) > 0 {
		rows, err := s.DB.Query(ctx, `SELECT id, full_name FROM "user" WHERE id = ANY($1)`, ids)
		if err != nil {
			s.answer(w, r, nil, err)
			return
		}
		type person struct {
			id   uuid.UUID
			name *string
		}
		people, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (person, error) {
			var p person
			return p, r.Scan(&p.id, &p.name)
		})
		if err != nil {
			s.answer(w, r, nil, err)
			return
		}
		yes, white := true, "#ffffff"
		for _, p := range people {
			name := "Игрок"
			if p.name != nil && *p.name != "" {
				name = *p.name
			}
			var hero *uuid.UUID
			if ch, ok := carry.Characters[p.id.String()]; ok && ch.ID != nil {
				if id, err := uuid.Parse(fmt.Sprint(ch.ID)); err == nil {
					hero = &id
				}
			}
			seat := lobbySeat{Name: name, Color: &white, CharacterID: hero, IsReady: &yes}
			seat.User.ID = p.id
			lobby.Players = append(lobby.Players, seat)
		}
	}
	step := c.Step
	session, err := s.startCampaign(ctx, c, lobby, &step)
	s.answerStart(w, r, session, err)
}
