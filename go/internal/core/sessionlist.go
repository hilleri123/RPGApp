package core

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/redis/go-redis/v9"
)

// Список идущих игр человека — GET /session (session_manager.list_sessions у Python). Игра, которой
// Redis не держит, в список не попадает; закрывает её следующий старт (closeLostApproaches), а не чтение.

func (s *Server) sessionListRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /session", s.listSessions)
	mux.HandleFunc("GET /session/{$}", s.listSessions)
}

// sessionPlayerOut — PlayerWithCharacter из строки player: готовности и персонажа у неё нет.
type sessionPlayerOut struct {
	GameSessionID *uuid.UUID `json:"game_session_id"`
	CharacterID   *uuid.UUID `json:"character_id"`
	Name          *string    `json:"name"`
	ID            uuid.UUID  `json:"id"`
	ApplicationID *uuid.UUID `json:"application_id"`
	JoinedAt      *pyTime    `json:"joined_at"`
	User          *userOut   `json:"user"`
	IsReady       bool       `json:"is_ready"`
	IsActive      bool       `json:"is_active"`
	Color         *string    `json:"color"`
	IconURL       *string    `json:"icon_url"`
	ImgURL        *string    `json:"img_url"`
	Character     any        `json:"character"`
}

// sessionPreview — GameSessionPreview.
type sessionPreview struct {
	ScenarioID         *uuid.UUID         `json:"scenario_id"`
	RuleIDStr          *string            `json:"rule_id_str"`
	Name               *string            `json:"name"`
	CreatedAt          *pyTime            `json:"created_at"`
	Master             *userOut           `json:"master"`
	Players            []sessionPlayerOut `json:"players"`
	CampaignID         *uuid.UUID         `json:"campaign_id"`
	CampaignStepIndex  *int               `json:"campaign_step_index"`
	CampaignName       *string            `json:"campaign_name"`
	CampaignTotalSteps *int               `json:"campaign_total_steps"`
	LaunchedScenarioID *uuid.UUID         `json:"launched_scenario_id"`
	PartyID            *uuid.UUID         `json:"party_id"`
	ApproachKind       *string            `json:"approach_kind"`
	ID                 uuid.UUID          `json:"id"`
	Scenario           *scenarioOut       `json:"scenario"`
}

func (s *Server) listSessions(w http.ResponseWriter, r *http.Request) {
	u, err := s.Who(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	out, err := s.sessionPreviews(r.Context(), &u.ID)
	for i := range out {
		out[i].hideContacts(u.ID)
	}
	s.answer(w, r, out, err)
}

// hideContacts — почта и Telegram в списке видны только свои.
func (p *sessionPreview) hideContacts(me uuid.UUID) {
	p.Master = p.Master.publicFor(me)
	if p.Scenario != nil {
		p.Scenario.User = p.Scenario.User.publicFor(me)
	}
	for i := range p.Players {
		p.Players[i].User = p.Players[i].User.publicFor(me)
	}
}

// sessionPreviews — идущие игры человека; user nil — все (так их видит админ).
func (s *Server) sessionPreviews(ctx context.Context, user *uuid.UUID) ([]sessionPreview, error) {
	rows, err := s.DB.Query(ctx, `SELECT g.id, g.scenario_id, g.name, g.created_at, g.master_id, g.campaign_id,
			g.campaign_step_index, g.launched_scenario_id, g.party_id
		FROM game_session g WHERE g.is_active = true AND NOT g.is_test
			AND ($1::uuid IS NULL OR g.master_id = $1 OR EXISTS (SELECT 1 FROM player p WHERE p.game_session_id = g.id AND p.user_id = $1))
		ORDER BY g.ctid`, user)
	if err != nil {
		return nil, err
	}
	type row struct {
		preview sessionPreview
		master  *uuid.UUID
		created *time.Time
	}
	found, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (row, error) {
		var x row
		p := &x.preview
		err := r.Scan(&p.ID, &p.ScenarioID, &p.Name, &x.created, &x.master, &p.CampaignID, &p.CampaignStepIndex,
			&p.LaunchedScenarioID, &p.PartyID)
		return x, err
	})
	if err != nil {
		return nil, err
	}
	out := []sessionPreview{}
	users := map[uuid.UUID]*userOut{}
	person := func(id *uuid.UUID) (*userOut, error) {
		if id == nil {
			return nil, nil
		}
		if u, ok := users[*id]; ok {
			return u, nil
		}
		u, err := scanUser(s.DB.QueryRow(ctx, `SELECT `+userColumns+` FROM "user" WHERE id = $1`, *id))
		if errors.Is(err, pgx.ErrNoRows) {
			users[*id] = nil
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		o := u.out()
		users[*id] = &o
		return &o, nil
	}
	for _, x := range found {
		live, err := s.liveApproach(ctx, x.preview.ID, x.preview.LaunchedScenarioID)
		if err != nil {
			return nil, err
		}
		if !live {
			continue
		}
		p := x.preview
		p.CreatedAt = timeOrNil(x.created)
		if p.Master, err = person(x.master); err != nil {
			return nil, err
		}
		if p.ScenarioID != nil {
			sc, err := s.scenarioByID(ctx, s.DB, *p.ScenarioID)
			if err == nil {
				if sc.User, err = person(sc.UserID); err != nil {
					return nil, err
				}
				p.Scenario, p.RuleIDStr = &sc, sc.RuleIDStr
			} else if !errors.Is(err, scenarioNotFound) {
				return nil, err
			}
		}
		if p.Players, err = s.sessionPlayers(ctx, p.ID, p.CreatedAt, person); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, nil
}

// sessionPlayers — игроки игры. joined_at у строки нет: Python ставит время запуска своего процесса,
// здесь — время начала игры.
func (s *Server) sessionPlayers(ctx context.Context, session uuid.UUID, joined *pyTime,
	person func(*uuid.UUID) (*userOut, error)) ([]sessionPlayerOut, error) {
	rows, err := s.DB.Query(ctx, `SELECT id, game_session_id, character_id, name, user_id, color, icon_url, img_url
		FROM player WHERE game_session_id = $1 ORDER BY ctid`, session)
	if err != nil {
		return nil, err
	}
	type row struct {
		out  sessionPlayerOut
		user *uuid.UUID
	}
	found, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (row, error) {
		var x row
		p := &x.out
		err := r.Scan(&p.ID, &p.GameSessionID, &p.CharacterID, &p.Name, &x.user, &p.Color, &p.IconURL, &p.ImgURL)
		p.IconURL, p.ImgURL = httpURL(p.IconURL), httpURL(p.ImgURL)
		p.IsActive, p.JoinedAt = true, joined
		return x, err
	})
	if err != nil {
		return nil, err
	}
	out := make([]sessionPlayerOut, 0, len(found))
	for _, x := range found {
		if x.out.User, err = person(x.user); err != nil {
			return nil, err
		}
		out = append(out, x.out)
	}
	return out, nil
}

// liveApproach — _is_live_approach: мир в Redis ещё принадлежит этой игре.
func (s *Server) liveApproach(ctx context.Context, session uuid.UUID, launched *uuid.UUID) (bool, error) {
	raw, err := s.Redis.Do(ctx, "JSON.GET", sessionKey(session, launched), "$.id", "$.approach_session_id").Text()
	if errors.Is(err, redis.Nil) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var doc map[string][]*string
	if json.Unmarshal([]byte(raw), &doc) != nil {
		return false, nil
	}
	field := "$.id"
	if launched != nil {
		field = "$.approach_session_id"
	}
	got := doc[field]
	if len(got) == 0 || got[0] == nil {
		return false, nil
	}
	id, ok := pyUUID(*got[0])
	return ok && id == session, nil
}
