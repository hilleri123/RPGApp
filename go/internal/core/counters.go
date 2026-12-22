package core

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Счётчики сценария — /scenarios/{id}/counters (app/routes/counters.py).

type counterOut struct {
	Name           string     `json:"name"`
	Description    *string    `json:"description"`
	Value          int        `json:"value"`
	MinValue       *int       `json:"min_value"`
	MaxValue       *int       `json:"max_value"`
	CharacterID    *uuid.UUID `json:"character_id"`
	Tags           []string   `json:"tags"`
	CardVersion    *string    `json:"card_version"`
	ID             uuid.UUID  `json:"id"`
	ScenarioID     uuid.UUID  `json:"scenario_id"`
	SourceEntityID *uuid.UUID `json:"source_entity_id"`
}

const counterColumns = `id, scenario_id, name, description, value, min_value, max_value, character_id, tags, source_entity_id`

func scanCounter(row pgx.Row) (counterOut, error) {
	var c counterOut
	err := row.Scan(&c.ID, &c.ScenarioID, &c.Name, &c.Description, &c.Value, &c.MinValue, &c.MaxValue,
		&c.CharacterID, &c.Tags, &c.SourceEntityID)
	return c, err
}

var counterNotFound = failure{status: http.StatusNotFound, detail: "Счётчик не найден"}

func (s *Server) counter(ctx context.Context, q querier, scenario, id uuid.UUID) (counterOut, error) {
	c, err := scanCounter(q.QueryRow(ctx, `SELECT `+counterColumns+` FROM counter WHERE scenario_id = $1 AND id = $2`, scenario, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return c, counterNotFound
	}
	return c, err
}

func (c counterOut) stamp() (counterOut, error) {
	c.CardVersion = nil
	v, err := fingerprint(c)
	c.CardVersion = &v
	return c, err
}

// clamp — значение в пределах счётчика.
func (c counterOut) clamp(v int) int {
	if c.MinValue != nil && v < *c.MinValue {
		v = *c.MinValue
	}
	if c.MaxValue != nil && v > *c.MaxValue {
		v = *c.MaxValue
	}
	return v
}

// counterChange — строка истории счётчика. Одинаковое значение историю не пишет.
func counterChange(ctx context.Context, tx pgx.Tx, counter uuid.UUID, old, next int, comment *string, user uuid.UUID) error {
	if old == next {
		return nil
	}
	_, err := tx.Exec(ctx, `INSERT INTO counter_change (id, counter_id, delta, old_value, new_value, comment, user_id, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, now())`, uuid.New(), counter, next-old, old, next, comment, user)
	return err
}

var notTheirCharacter = failure{status: http.StatusBadRequest, detail: "Персонаж не принадлежит сценарию"}

func characterInScenario(ctx context.Context, tx pgx.Tx, scenario, character uuid.UUID) error {
	var ok bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM player_character p JOIN character_scenario cs
		ON cs.character_id = p.id WHERE p.id = $1 AND cs.scenario_id = $2)`, character, scenario).Scan(&ok)
	if err == nil && !ok {
		return notTheirCharacter
	}
	return err
}

func (s *Server) counterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /scenarios/{scenario_id}/counters", s.listCounters)
	mux.HandleFunc("GET /scenarios/{scenario_id}/counters/{counter_id}", s.getCounter)
	mux.HandleFunc("POST /scenarios/{scenario_id}/counters", s.createCounter)
	mux.HandleFunc("PUT /scenarios/{scenario_id}/counters/{counter_id}", s.updateCounter)
	mux.HandleFunc("POST /scenarios/{scenario_id}/counters/{counter_id}/adjust", s.adjustCounter)
	mux.HandleFunc("GET /scenarios/{scenario_id}/counters/{counter_id}/history", s.counterHistory)
	mux.HandleFunc("DELETE /scenarios/{scenario_id}/counters/{counter_id}", s.deleteCounter)
}

func (s *Server) listCounters(w http.ResponseWriter, r *http.Request) {
	_, sc, err := s.ScenarioRead(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	rows, err := s.DB.Query(r.Context(), `SELECT `+counterColumns+` FROM counter WHERE scenario_id = $1`, sc.ID)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (counterOut, error) { return scanCounter(row) })
	if out == nil {
		out = []counterOut{}
	}
	s.answer(w, r, out, err)
}

func (s *Server) getCounter(w http.ResponseWriter, r *http.Request) {
	_, sc, err := s.ScenarioRead(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	id, err := PathID(r, "counter_id")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	c, err := s.counter(r.Context(), s.DB, sc.ID, id)
	if err == nil {
		c, err = c.stamp()
	}
	s.answer(w, r, c, err)
}

func readCounter(r *http.Request) (*Body, counterOut, error) {
	b, err := ReadBody(r)
	if err != nil {
		return nil, counterOut{}, err
	}
	var c counterOut
	b.Required("name")
	if name := b.Str("name", false); name != nil {
		c.Name = *name
	}
	c.Description = b.Str("description", true)
	c.Value = b.Int("value", 0)
	c.MinValue = b.IntOrNil("min_value")
	c.MaxValue = b.IntOrNil("max_value")
	c.CharacterID = b.UUID("character_id")
	c.Tags = b.Strs("tags")
	return b, c, b.Err()
}

func (s *Server) createCounter(w http.ResponseWriter, r *http.Request) {
	e, err := s.ScenarioEdit(w, r, PermEditPartial)
	defer e.Release()
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	_, in, err := readCounter(r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	out, err := inTx(ctx, s, func(tx pgx.Tx) (counterOut, error) {
		if in.CharacterID != nil {
			if err := characterInScenario(ctx, tx, e.Scenario.ID, *in.CharacterID); err != nil {
				return counterOut{}, err
			}
		}
		tags, err := NewTags(ctx, tx, r, e.Scenario.ID, in.Tags)
		if err != nil {
			return counterOut{}, err
		}
		id := uuid.New()
		if _, err := tx.Exec(ctx, `INSERT INTO counter (id, scenario_id, name, description, value, min_value, max_value,
			character_id, tags) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
			id, e.Scenario.ID, in.Name, in.Description, in.Value, in.MinValue, in.MaxValue, in.CharacterID,
			jsonOrNull(tags)); err != nil {
			return counterOut{}, err
		}
		if err := FrontTags(ctx, tx, e.Scenario.ID, FrontCounter, id, nil, tags); err != nil {
			return counterOut{}, err
		}
		if err := TouchEdited(ctx, tx, e.Scenario.ID); err != nil {
			return counterOut{}, err
		}
		return s.counter(ctx, tx, e.Scenario.ID, id)
	})
	e.Release()
	if err == nil && e.Scenario.IsSnapshot {
		s.Changed(ctx, e.Scenario.ID, []string{"counters"}, nil)
	}
	s.answer(w, r, out, err)
}

func (s *Server) updateCounter(w http.ResponseWriter, r *http.Request) {
	e, err := s.ScenarioEdit(w, r, PermEditPartial)
	defer e.Release()
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	id, err := PathID(r, "counter_id")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	b, in, err := readCounter(r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	expected := b.Str("card_version", true)
	if err := b.Err(); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	out, err := inTx(ctx, s, func(tx pgx.Tx) (counterOut, error) {
		cur, err := s.counter(ctx, tx, e.Scenario.ID, id)
		if err != nil {
			return cur, err
		}
		if err := checkCard(cur, expected); err != nil {
			return cur, err
		}
		if b.Has("character_id") && in.CharacterID != nil {
			if err := characterInScenario(ctx, tx, e.Scenario.ID, *in.CharacterID); err != nil {
				return cur, err
			}
		}
		next := cur
		next.Name = in.Name
		if b.Has("description") {
			next.Description = in.Description
		}
		if b.Has("min_value") {
			next.MinValue = in.MinValue
		}
		if b.Has("max_value") {
			next.MaxValue = in.MaxValue
		}
		if b.Has("character_id") {
			next.CharacterID = in.CharacterID
		}
		if b.Has("tags") {
			next.Tags = in.Tags
		}
		if b.Has("value") {
			next.Value = next.clamp(in.Value)
			if err := counterChange(ctx, tx, id, cur.Value, next.Value, nil, e.User.ID); err != nil {
				return cur, err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE counter SET name = $3, description = $4, value = $5, min_value = $6,
			max_value = $7, character_id = $8, tags = $9 WHERE scenario_id = $1 AND id = $2`,
			e.Scenario.ID, id, next.Name, next.Description, next.Value, next.MinValue, next.MaxValue,
			next.CharacterID, jsonOrNull(next.Tags)); err != nil {
			return cur, err
		}
		if b.Has("tags") {
			if err := FrontTags(ctx, tx, e.Scenario.ID, FrontCounter, id, cur.Tags, next.Tags); err != nil {
				return cur, err
			}
		}
		if err := TouchEdited(ctx, tx, e.Scenario.ID); err != nil {
			return cur, err
		}
		fresh, err := s.counter(ctx, tx, e.Scenario.ID, id)
		if err != nil {
			return fresh, err
		}
		return fresh.stamp()
	})
	e.Release()
	if err == nil && e.Scenario.IsSnapshot {
		s.Changed(ctx, e.Scenario.ID, []string{"counters"}, nil)
	}
	s.answer(w, r, out, err)
}

func (s *Server) adjustCounter(w http.ResponseWriter, r *http.Request) {
	e, err := s.ScenarioEdit(w, r, PermEditPartial)
	defer e.Release()
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	id, err := PathID(r, "counter_id")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	b, err := ReadBody(r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	b.Required("delta")
	delta := b.Int("delta", 0)
	comment := b.Str("comment", true)
	if err := b.Err(); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	if comment != nil {
		if t := strings.TrimSpace(*comment); t != "" {
			comment = &t
		} else {
			comment = nil
		}
	}
	ctx := r.Context()
	out, err := inTx(ctx, s, func(tx pgx.Tx) (counterOut, error) {
		cur, err := s.counter(ctx, tx, e.Scenario.ID, id)
		if err != nil {
			return cur, err
		}
		next := cur.clamp(cur.Value + delta)
		if err := counterChange(ctx, tx, id, cur.Value, next, comment, e.User.ID); err != nil {
			return cur, err
		}
		if _, err := tx.Exec(ctx, `UPDATE counter SET value = $2 WHERE id = $1`, id, next); err != nil {
			return cur, err
		}
		if err := TouchEdited(ctx, tx, e.Scenario.ID); err != nil {
			return cur, err
		}
		return s.counter(ctx, tx, e.Scenario.ID, id)
	})
	e.Release()
	if err == nil && e.Scenario.IsSnapshot {
		s.Changed(ctx, e.Scenario.ID, []string{"counters"}, nil)
	}
	s.answer(w, r, out, err)
}

type counterChangeOut struct {
	ID        uuid.UUID  `json:"id"`
	CounterID uuid.UUID  `json:"counter_id"`
	Delta     int        `json:"delta"`
	OldValue  int        `json:"old_value"`
	NewValue  int        `json:"new_value"`
	Comment   *string    `json:"comment"`
	UserID    *uuid.UUID `json:"user_id"`
	CreatedAt pyTime     `json:"created_at"`
}

func (s *Server) counterHistory(w http.ResponseWriter, r *http.Request) {
	_, sc, err := s.ScenarioRead(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	id, err := PathID(r, "counter_id")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	limit, err := queryInt(r, "limit", 50, 1, 200)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	if _, err := s.counter(ctx, s.DB, sc.ID, id); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	rows, err := s.DB.Query(ctx, `SELECT id, counter_id, delta, old_value, new_value, comment, user_id, created_at
		FROM counter_change WHERE counter_id = $1 ORDER BY created_at DESC LIMIT $2`, id, limit)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (counterChangeOut, error) {
		var c counterChangeOut
		var at time.Time
		err := row.Scan(&c.ID, &c.CounterID, &c.Delta, &c.OldValue, &c.NewValue, &c.Comment, &c.UserID, &at)
		c.CreatedAt = pyTime(at)
		return c, err
	})
	if out == nil {
		out = []counterChangeOut{}
	}
	s.answer(w, r, out, err)
}

func (s *Server) deleteCounter(w http.ResponseWriter, r *http.Request) {
	e, err := s.ScenarioEdit(w, r, PermEditPartial)
	defer e.Release()
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	id, err := PathID(r, "counter_id")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	_, err = inTx(ctx, s, func(tx pgx.Tx) (struct{}, error) {
		cur, err := s.counter(ctx, tx, e.Scenario.ID, id)
		if err != nil {
			return struct{}{}, err
		}
		if err := launchedDeletable(e.Scenario, cur.SourceEntityID); err != nil {
			return struct{}{}, err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM counter WHERE id = $1`, id); err != nil {
			return struct{}{}, err
		}
		return struct{}{}, TouchEdited(ctx, tx, e.Scenario.ID)
	})
	e.Release()
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	if e.Scenario.IsSnapshot {
		s.Changed(ctx, e.Scenario.ID, []string{"counters"}, nil)
	}
	w.WriteHeader(http.StatusNoContent)
}

// queryInt — целое из строки запроса в пределах [low, high], как Query(ge=, le=) у FastAPI.
func queryInt(r *http.Request, name string, fallback, low, high int) (int, error) {
	raw, ok := r.URL.Query()[name]
	if !ok || len(raw) == 0 {
		return fallback, nil
	}
	v := raw[len(raw)-1]
	n, err := strconv.Atoi(strings.TrimSpace(v))
	var p problem
	switch {
	case err != nil:
		p = problem{Type: "int_parsing", Msg: "Input should be a valid integer, unable to parse string as an integer"}
	case n < low:
		p = problem{Type: "greater_than_equal", Msg: "Input should be greater than or equal to " + strconv.Itoa(low)}
	case n > high:
		p = problem{Type: "less_than_equal", Msg: "Input should be less than or equal to " + strconv.Itoa(high)}
	default:
		return n, nil
	}
	p.Loc = []any{"query", name}
	return 0, failure{status: http.StatusUnprocessableEntity, problems: []problem{p}}
}
