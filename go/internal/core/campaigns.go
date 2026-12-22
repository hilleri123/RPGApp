package core

import (
	"context"
	"errors"
	"net/http"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Кампании — app/routes/campaigns.py и app/services/campaign_service.py. Старт и продолжение
// кампании собирают лобби и запускают игру — они пока у Python.

var campaignNotFound = failure{status: http.StatusNotFound, detail: "Campaign not found"}

func (s *Server) campaignRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /campaigns", s.listCampaigns)
	mux.HandleFunc("GET /campaigns/{$}", s.listCampaigns)
	mux.HandleFunc("POST /campaigns", s.createCampaign)
	mux.HandleFunc("POST /campaigns/{$}", s.createCampaign)
	mux.HandleFunc("GET /campaigns/profile/me", s.campaignProfile)
	mux.HandleFunc("GET /campaigns/{campaign_id}", s.getCampaign)
	mux.HandleFunc("PATCH /campaigns/{campaign_id}", s.updateCampaign)
	mux.HandleFunc("DELETE /campaigns/{campaign_id}", s.deleteCampaign)
}

type campaignScenarioOut struct {
	ID            uuid.UUID `json:"id"`
	ScenarioID    uuid.UUID `json:"scenario_id"`
	OrderNum      int       `json:"order_num"`
	TitleOverride *string   `json:"title_override"`
	ScenarioName  *string   `json:"scenario_name"`
}

type campaignOut struct {
	Name               string                `json:"name"`
	Description        *string               `json:"description"`
	RuleIDStr          *string               `json:"rule_id_str"`
	ID                 uuid.UUID             `json:"id"`
	MasterID           uuid.UUID             `json:"master_id"`
	CurrentStepIndex   int                   `json:"current_step_index"`
	IsActive           bool                  `json:"is_active"`
	CreatedAt          *pyTime               `json:"created_at"`
	UpdatedAt          *pyTime               `json:"updated_at"`
	Scenarios          []campaignScenarioOut `json:"scenarios"`
	HasCarryover       bool                  `json:"has_carryover"`
	CanContinue        bool                  `json:"can_continue"`
	PrepScenarioID     *uuid.UUID            `json:"prep_scenario_id"`
	LaunchedScenarioID *uuid.UUID            `json:"launched_scenario_id"`
}

func pyTimeOrNil(t *time.Time) *pyTime {
	if t == nil {
		return nil
	}
	v := pyTime(*t)
	return &v
}

// campaigns — кампании по условию, как _campaign_to_out: шаги по order_num, есть ли что продолжать.
func (s *Server) campaigns(ctx context.Context, where string, args ...any) ([]campaignOut, error) {
	// bool(carryover_state): пустой объект, пустой список и null — «нет».
	rows, err := s.DB.Query(ctx, `SELECT id, name, description, rule_id_str, master_id, current_step_index, is_active,
			created_at, updated_at, prep_scenario_id, launched_scenario_id,
			coalesce(carryover_state::text NOT IN ('null', '{}', '[]', '""', '0', 'false'), false)
		FROM campaign `+where, args...)
	if err != nil {
		return nil, err
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (campaignOut, error) {
		var c campaignOut
		var created, updated *time.Time
		err := r.Scan(&c.ID, &c.Name, &c.Description, &c.RuleIDStr, &c.MasterID, &c.CurrentStepIndex, &c.IsActive,
			&created, &updated, &c.PrepScenarioID, &c.LaunchedScenarioID, &c.HasCarryover)
		c.CreatedAt, c.UpdatedAt = pyTimeOrNil(created), pyTimeOrNil(updated)
		return c, err
	})
	if err != nil {
		return nil, err
	}
	for i := range list {
		c := &list[i]
		lrows, err := s.DB.Query(ctx, `SELECT l.id, l.scenario_id, l.order_num, l.title_override, s.name
			FROM campaign_scenario l LEFT JOIN scenario s ON s.id = l.scenario_id
			WHERE l.campaign_id = $1 ORDER BY l.order_num, l.ctid`, c.ID)
		if err != nil {
			return nil, err
		}
		links, err := pgx.CollectRows(lrows, func(r pgx.CollectableRow) (campaignScenarioOut, error) {
			var l campaignScenarioOut
			return l, r.Scan(&l.ID, &l.ScenarioID, &l.OrderNum, &l.TitleOverride, &l.ScenarioName)
		})
		if err != nil {
			return nil, err
		}
		c.Scenarios = orEmpty(links)
		c.CanContinue = c.IsActive && len(links) > 0 && c.CurrentStepIndex < len(links) && c.HasCarryover
	}
	return orEmpty(list), nil
}

func (s *Server) campaign(ctx context.Context, id, master uuid.UUID) (campaignOut, error) {
	list, err := s.campaigns(ctx, `WHERE id = $1`, id)
	if err != nil {
		return campaignOut{}, err
	}
	if len(list) == 0 || list[0].MasterID != master {
		return campaignOut{}, campaignNotFound
	}
	return list[0], nil
}

func (s *Server) listCampaigns(w http.ResponseWriter, r *http.Request) {
	u, err := s.master(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	out, err := s.campaigns(r.Context(), `WHERE master_id = $1 ORDER BY updated_at DESC`, u.ID)
	s.answer(w, r, out, err)
}

func (s *Server) campaignFromPath(w http.ResponseWriter, r *http.Request) (User, uuid.UUID, error) {
	u, err := s.master(w, r)
	if err != nil {
		return u, uuid.Nil, err
	}
	id, err := PathID(r, "campaign_id")
	return u, id, err
}

func (s *Server) getCampaign(w http.ResponseWriter, r *http.Request) {
	u, id, err := s.campaignFromPath(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	out, err := s.campaign(r.Context(), id, u.ID)
	s.answer(w, r, out, err)
}

type campaignLink struct {
	scenario uuid.UUID
	order    int
	title    *string
}

// campaignLinks — список CampaignScenarioLinkIn.
func campaignLinks(b *Body, name string) ([]campaignLink, bool) {
	raw, ok := b.fields[name]
	if !ok || isNull(raw) {
		return nil, false
	}
	var links []campaignLink
	for _, item := range b.AttrObjects(name) {
		item.Required("scenario_id")
		id := item.UUID("scenario_id")
		if item.Has("scenario_id") && isNull(item.fields["scenario_id"]) {
			item.bad("scenario_id", "uuid_type", "UUID input should be a string, bytes or UUID object")
		}
		l := campaignLink{order: item.Int("order_num", 0), title: item.Str("title_override", true)}
		if id != nil {
			l.scenario = *id
		}
		links = append(links, l)
	}
	return links, true
}

// byOrder — sorted(links, key=order_num): равные сохраняют порядок.
func byOrder(links []campaignLink) []campaignLink {
	out := append([]campaignLink{}, links...)
	sort.SliceStable(out, func(i, j int) bool { return out[i].order < out[j].order })
	return out
}

func insertLinks(ctx context.Context, tx pgx.Tx, campaign uuid.UUID, links []campaignLink) error {
	for _, l := range links {
		if _, err := tx.Exec(ctx, `INSERT INTO campaign_scenario (id, campaign_id, scenario_id, order_num, title_override)
			VALUES ($1, $2, $3, $4, $5)`, uuid.New(), campaign, l.scenario, l.order, l.title); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) createCampaign(w http.ResponseWriter, r *http.Request) {
	u, err := s.master(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	b, err := ReadBody(r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	b.Required("name")
	name := b.Str("name", false)
	description, rule := b.Str("description", true), b.Str("rule_id_str", true)
	if b.Has("scenarios") && isNull(b.fields["scenarios"]) {
		b.bad("scenarios", "list_type", "Input should be a valid list")
	}
	links, _ := campaignLinks(b, "scenarios")
	if err := b.Err(); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	id := uuid.New()
	var prep *uuid.UUID
	if len(links) > 0 {
		first := byOrder(links)[0].scenario
		prep = &first
	}
	_, err = inTx(ctx, s, func(tx pgx.Tx) (struct{}, error) {
		now := time.Now().UTC()
		if _, err := tx.Exec(ctx, `INSERT INTO campaign (id, name, description, master_id, rule_id_str, current_step_index,
				is_active, prep_scenario_id, created_at, updated_at) VALUES ($1, $2, $3, $4, $5, 0, true, $6, $7, $7)`,
			id, *name, description, u.ID, rule, prep, now); err != nil {
			return struct{}{}, err
		}
		return struct{}{}, insertLinks(ctx, tx, id, links)
	})
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	out, err := s.campaign(ctx, id, u.ID)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	write(w, http.StatusCreated, out)
}

func (s *Server) updateCampaign(w http.ResponseWriter, r *http.Request) {
	u, id, err := s.campaignFromPath(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	b, err := ReadBody(r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	name, description, rule := b.Str("name", true), b.Str("description", true), b.Str("rule_id_str", true)
	links, replace := campaignLinks(b, "scenarios")
	step := b.IntOrNil("current_step_index")
	active := b.LaxBool("is_active")
	if err := b.Err(); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	_, err = inTx(ctx, s, func(tx pgx.Tx) (struct{}, error) {
		var master uuid.UUID
		var current int
		var launched *uuid.UUID
		err := tx.QueryRow(ctx, `SELECT master_id, current_step_index, launched_scenario_id FROM campaign WHERE id = $1 FOR UPDATE`, id).
			Scan(&master, &current, &launched)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && master != u.ID) {
			return struct{}{}, campaignNotFound
		}
		if err != nil {
			return struct{}{}, err
		}
		if step != nil {
			current = *step
		}
		if _, err := tx.Exec(ctx, `UPDATE campaign SET name = coalesce($2, name), description = coalesce($3, description),
				rule_id_str = coalesce($4, rule_id_str), current_step_index = $5, is_active = coalesce($6, is_active),
				updated_at = $7 WHERE id = $1`, id, name, description, rule, current, active, time.Now().UTC()); err != nil {
			return struct{}{}, err
		}
		if !replace {
			return struct{}{}, nil
		}
		if _, err := tx.Exec(ctx, `DELETE FROM campaign_scenario WHERE campaign_id = $1`, id); err != nil {
			return struct{}{}, err
		}
		if err := insertLinks(ctx, tx, id, links); err != nil {
			return struct{}{}, err
		}
		if launched == nil && len(links) > 0 {
			ordered := byOrder(links)
			_, err := tx.Exec(ctx, `UPDATE campaign SET prep_scenario_id = $2 WHERE id = $1`, id,
				ordered[min(current, len(ordered)-1)].scenario)
			return struct{}{}, err
		}
		return struct{}{}, nil
	})
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	out, err := s.campaign(ctx, id, u.ID)
	s.answer(w, r, out, err)
}

func (s *Server) deleteCampaign(w http.ResponseWriter, r *http.Request) {
	u, id, err := s.campaignFromPath(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	_, err = inTx(ctx, s, func(tx pgx.Tx) (struct{}, error) {
		var master uuid.UUID
		err := tx.QueryRow(ctx, `SELECT master_id FROM campaign WHERE id = $1 FOR UPDATE`, id).Scan(&master)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && master != u.ID) {
			return struct{}{}, campaignNotFound
		}
		if err != nil {
			return struct{}{}, err
		}
		// Как ORM: игры кампании остаются без неё, шаги удаляются вместе с ней.
		for _, q := range []string{`UPDATE game_session SET campaign_id = NULL WHERE campaign_id = $1`,
			`DELETE FROM campaign_scenario WHERE campaign_id = $1`, `DELETE FROM campaign WHERE id = $1`} {
			if _, err := tx.Exec(ctx, q, id); err != nil {
				return struct{}{}, err
			}
		}
		return struct{}{}, nil
	})
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

type campaignHistoryItem struct {
	SessionID    uuid.UUID  `json:"session_id"`
	SessionName  string     `json:"session_name"`
	CampaignID   *uuid.UUID `json:"campaign_id"`
	CampaignName *string    `json:"campaign_name"`
	StepIndex    *int       `json:"step_index"`
	TotalSteps   *int       `json:"total_steps"`
	CreatedAt    *pyTime    `json:"created_at"`
	FinishedAt   *pyTime    `json:"finished_at"`
	Role         string     `json:"role"`
	IsActive     bool       `json:"is_active"`
}

func (s *Server) campaignProfile(w http.ResponseWriter, r *http.Request) {
	u, err := s.Who(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	mine, err := s.campaigns(ctx, `WHERE master_id = $1 ORDER BY updated_at DESC`, u.ID)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	rows, err := s.DB.Query(ctx, `SELECT g.id, coalesce(g.name, ''), g.campaign_id, c.name, g.campaign_step_index,
			CASE WHEN c.id IS NULL THEN NULL ELSE (SELECT count(*)::int FROM campaign_scenario l WHERE l.campaign_id = c.id) END,
			g.created_at, g.finished_at, g.master_id IS NOT DISTINCT FROM $1, coalesce(g.is_active, false)
		FROM game_session g LEFT JOIN campaign c ON c.id = g.campaign_id
		WHERE g.master_id = $1 OR EXISTS (SELECT 1 FROM player p WHERE p.game_session_id = g.id AND p.user_id = $1)
		ORDER BY g.created_at DESC LIMIT 100`, u.ID)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	history, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (campaignHistoryItem, error) {
		var h campaignHistoryItem
		var created, finished *time.Time
		var master bool
		err := r.Scan(&h.SessionID, &h.SessionName, &h.CampaignID, &h.CampaignName, &h.StepIndex, &h.TotalSteps,
			&created, &finished, &master, &h.IsActive)
		h.CreatedAt, h.FinishedAt = pyTimeOrNil(created), pyTimeOrNil(finished)
		h.Role = "player"
		if master {
			h.Role = "master"
		}
		return h, err
	})
	s.answer(w, r, map[string]any{"as_master": mine, "session_history": orEmpty(history)}, err)
}
