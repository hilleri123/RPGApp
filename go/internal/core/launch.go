package core

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Первый запуск заготовки (POST /launched-scenarios/launch) и копия сценария мастеру
// (POST /scenarios/{id}/duplicate). Обе собирает клонер (cloner.go).

func (s *Server) launchRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /launched-scenarios/launch", s.launchPrep)
	mux.HandleFunc("POST /scenarios/{scenario_id}/duplicate", s.duplicateScenario)
}

var prepNotFound = failure{status: http.StatusNotFound, detail: "prep scenario not found"}

// defaultParty — ensure_default_party: первая партия запущенного сценария, при нужде новая.
func defaultParty(ctx context.Context, tx pgx.Tx, launched uuid.UUID) (uuid.UUID, error) {
	var party uuid.UUID
	err := tx.QueryRow(ctx, `SELECT id FROM scenario_party WHERE launched_scenario_id = $1 ORDER BY sort_order LIMIT 1`,
		launched).Scan(&party)
	if err == nil || !errors.Is(err, pgx.ErrNoRows) {
		return party, err
	}
	party = uuid.New()
	_, err = tx.Exec(ctx, `INSERT INTO scenario_party (id, launched_scenario_id, name, filter_tags, sort_order, created_at)
		VALUES ($1, $2, 'Партия 1', '["party:default"]', 0, now())`, party, launched)
	return party, err
}

// launchClone — launch_scenario: копия заготовки, которая дальше живёт между подходами.
func launchClone(ctx context.Context, tx pgx.Tx, prep uuid.UUID, name, mode string) (*cloner, error) {
	var owner uuid.UUID
	if err := tx.QueryRow(ctx, `SELECT user_id FROM scenario WHERE id = $1`, prep).Scan(&owner); err != nil {
		return nil, err
	}
	c, err := cloneScenario(ctx, tx, prep, name, owner, true)
	if err != nil {
		return nil, err
	}
	_, err = tx.Exec(ctx, `UPDATE scenario SET lifecycle_status = 'running', launch_mode = $2, source_scenario_id = $3
		WHERE id = $1`, c.dst, mode, prep)
	return c, err
}

func (s *Server) launchPrep(w http.ResponseWriter, r *http.Request) {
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
	b.Required("prep_scenario_id")
	prepID := b.UUID("prep_scenario_id")
	if b.Has("prep_scenario_id") && isNull(b.fields["prep_scenario_id"]) {
		b.bad("prep_scenario_id", "uuid_type", "UUID input should be a string, bytes or UUID object")
	}
	name := b.Str("name", true)
	mode := b.Str("launch_mode", false)
	if err := b.Err(); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	launchMode := "multi_party"
	if mode != nil {
		launchMode = *mode
	}
	ctx := r.Context()
	type result struct {
		Launched launchedOut `json:"launched_scenario"`
		Party    partyOut    `json:"default_party"`
	}
	out, err := inTx(ctx, s, func(tx pgx.Tx) (result, error) {
		var prepName string
		var owner *uuid.UUID
		var snapshot bool
		err := tx.QueryRow(ctx, `SELECT name, user_id, coalesce(is_session_snapshot, false) FROM scenario WHERE id = $1`,
			*prepID).Scan(&prepName, &owner, &snapshot)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && snapshot) {
			return result{}, prepNotFound
		}
		if err != nil {
			return result{}, err
		}
		if owner == nil || *owner != u.ID {
			return result{}, forbidden
		}
		title := prepName
		if name != nil && *name != "" {
			title = *name
		}
		c, err := launchClone(ctx, tx, *prepID, title, launchMode)
		if err != nil {
			return result{}, err
		}
		if err := s.adoptForeign(ctx, tx, c.dst); err != nil {
			return result{}, err
		}
		party, err := defaultParty(ctx, tx, c.dst)
		if err != nil {
			return result{}, err
		}
		l, err := scanLaunched(tx.QueryRow(ctx, `SELECT `+launchedCols+` FROM scenario WHERE id = $1`, c.dst))
		if err != nil {
			return result{}, err
		}
		var parties []partyOut
		rows, err := tx.Query(ctx, `SELECT id, launched_scenario_id, name, coalesce(filter_tags::text, '[]'), sort_order
			FROM scenario_party WHERE id = $1`, party)
		if err != nil {
			return result{}, err
		}
		parties, err = pgx.CollectRows(rows, scanParty)
		if err != nil {
			return result{}, err
		}
		return result{Launched: l, Party: parties[0]}, nil
	})
	s.answer(w, r, out, err)
}

func (s *Server) duplicateScenario(w http.ResponseWriter, r *http.Request) {
	u, err := s.master(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	id, idErr := PathID(r, "scenario_id")
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxBody))
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	// Тело необязательно: пустое и null — копия с именем по умолчанию.
	var name *string
	if trimmed := bytes.TrimSpace(raw); len(trimmed) > 0 && !isNull(trimmed) {
		b, err := parseBody(raw)
		if err != nil {
			s.answer(w, r, nil, mergeProblems(idErr, err))
			return
		}
		name = b.Str("name", true)
		if err := b.Err(); err != nil {
			s.answer(w, r, nil, mergeProblems(idErr, err))
			return
		}
	}
	if idErr != nil {
		s.answer(w, r, nil, idErr)
		return
	}
	ctx := r.Context()
	sc, err := s.scenario(ctx, s.DB, id)
	if err == nil && sc.IsSnapshot {
		err = failure{status: http.StatusBadRequest, detail: "Нельзя копировать снимок сессии"}
	}
	if err == nil {
		var perm string
		perm, err = s.permission(ctx, s.DB, u, sc)
		if err == nil && !atLeast(perm, PermRead) {
			err = failure{status: http.StatusForbidden, detail: "Недостаточно прав для копирования"}
		}
	}
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	out, err := inTx(ctx, s, func(tx pgx.Tx) (scenarioOut, error) {
		title := ""
		if name != nil && *name != "" {
			title = *name
		} else {
			var srcName string
			if err := tx.QueryRow(ctx, `SELECT name FROM scenario WHERE id = $1`, id).Scan(&srcName); err != nil {
				return scenarioOut{}, err
			}
			title = srcName + " (копия)"
		}
		c, err := cloneScenario(ctx, tx, id, title, u.ID, false)
		if err != nil {
			return scenarioOut{}, err
		}
		if err := s.adoptForeign(ctx, tx, c.dst); err != nil {
			return scenarioOut{}, err
		}
		if err := c.copyTemplateSet(); err != nil {
			return scenarioOut{}, err
		}
		out, err := s.scenarioByID(ctx, tx, c.dst)
		perm := PermAll
		out.Permission = &perm
		return out, err
	})
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	write(w, http.StatusCreated, out)
}
