package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Пул тегов сценария — /scenarios/{id}/tags (app/routes/scenario_tags.py).

type tagOut struct {
	Key         string     `json:"key"`
	Label       string     `json:"label"`
	Description *string    `json:"description"`
	Color       *string    `json:"color"`
	Kind        string     `json:"kind"`
	ID          uuid.UUID  `json:"id"`
	ScenarioID  uuid.UUID  `json:"scenario_id"`
	FrontID     *uuid.UUID `json:"front_id"`
}

const tagColumns = `id, scenario_id, key, label, description, color, kind, front_id`

func scanTag(row pgx.Row) (tagOut, error) {
	var t tagOut
	err := row.Scan(&t.ID, &t.ScenarioID, &t.Key, &t.Label, &t.Description, &t.Color, &t.Kind, &t.FrontID)
	return t, err
}

func collectTags(rows pgx.Rows) ([]tagOut, error) {
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (tagOut, error) { return scanTag(row) })
	if out == nil {
		out = []tagOut{}
	}
	return out, err
}

var tagNotFound = failure{status: http.StatusNotFound, detail: "Tag not found"}

func (s *Server) tag(ctx context.Context, q querier, scenario, id uuid.UUID) (tagOut, error) {
	t, err := scanTag(q.QueryRow(ctx, `SELECT `+tagColumns+` FROM scenario_tag WHERE id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && t.ScenarioID != scenario) {
		return t, tagNotFound
	}
	return t, err
}

var slugJunk = regexp.MustCompile(`[^a-z0-9_]+`)

// slugKey — ключ тега из того, что ввёл мастер (slugify_key у Python). Кириллица выпадает.
func slugKey(raw string) string {
	base := strings.ToLower(strings.TrimSpace(raw))
	base = strings.NewReplacer("-", "_", " ", "_").Replace(base)
	base = strings.Trim(slugJunk.ReplaceAllString(base, ""), "_")
	if base == "" {
		base = "tag"
	}
	if len(base) > 80 {
		base = base[:80]
	}
	return base
}

func uniqueTagKey(ctx context.Context, tx pgx.Tx, scenario uuid.UUID, desired string) (string, error) {
	key := slugKey(desired)
	var taken []string
	if err := tx.QueryRow(ctx, `SELECT coalesce(array_agg(key), '{}') FROM scenario_tag WHERE scenario_id = $1`,
		scenario).Scan(&taken); err != nil {
		return "", err
	}
	if !slices.Contains(taken, key) {
		return key, nil
	}
	for i := 2; i < 1000; i++ {
		if c := fmt.Sprintf("%s_%d", key, i); !slices.Contains(taken, c) {
			return c, nil
		}
	}
	return key + "_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:8], nil
}

// taggedTables — всё, у чего есть теги в сценарии. Персонаж связан со сценарием отдельной строкой.
var taggedTables = []string{"npc", "game_item", "player_character", "location", "story_beat", "note", "counter", "obstacle"}

func inScenario(table string) string {
	if table == "player_character" {
		return `id IN (SELECT character_id FROM character_scenario WHERE scenario_id = $1)`
	}
	return `scenario_id = $1`
}

// retag переписывает тег у всех объектов сценария: new == nil — снять.
func retag(ctx context.Context, tx pgx.Tx, scenario uuid.UUID, old string, new *string) error {
	var heroes []uuid.UUID
	for _, table := range taggedTables {
		rows, err := tx.Query(ctx, `SELECT id, tags FROM `+table+` WHERE `+inScenario(table)+
			` AND json_typeof(tags) = 'array' AND tags::jsonb ? $2`, scenario, old)
		if err != nil {
			return err
		}
		type row struct {
			id   uuid.UUID
			tags []any
		}
		found, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (row, error) {
			var x row
			return x, r.Scan(&x.id, &x.tags)
		})
		if err != nil {
			return err
		}
		for _, x := range found {
			next := make([]any, 0, len(x.tags))
			for _, t := range x.tags {
				switch {
				case t != old:
					next = append(next, t)
				case new != nil:
					next = append(next, *new)
				}
			}
			raw, _ := json.Marshal(next)
			if _, err := tx.Exec(ctx, `UPDATE `+table+` SET tags = $2 WHERE id = $1`, x.id, string(raw)); err != nil {
				return err
			}
			if table == "player_character" {
				heroes = append(heroes, x.id)
			}
		}
	}
	if len(heroes) > 0 {
		// Правка персонажа отмечает все сценарии, где он есть.
		var also []uuid.UUID
		if err := tx.QueryRow(ctx, `SELECT coalesce(array_agg(DISTINCT scenario_id), '{}') FROM character_scenario
			WHERE character_id = ANY($1)`, heroes).Scan(&also); err != nil {
			return err
		}
		if err := TouchEdited(ctx, tx, also...); err != nil {
			return err
		}
	}
	return gameTagsReplaced(ctx, tx, scenario, old, new)
}

// gameTagsReplaced — тег переименовали или удалили: игры этого сценария не должны ставить прежний.
func gameTagsReplaced(ctx context.Context, tx pgx.Tx, scenario uuid.UUID, old string, new *string) error {
	rows, err := tx.Query(ctx, `SELECT id, default_tags FROM game_session WHERE scenario_id = $1
		AND default_tags IS NOT NULL AND json_typeof(default_tags) = 'array'`, scenario)
	if err != nil {
		return err
	}
	type game struct {
		id   uuid.UUID
		tags []string
	}
	games, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (game, error) {
		var g game
		return g, r.Scan(&g.id, &g.tags)
	})
	if err != nil {
		return err
	}
	for _, g := range games {
		if !slices.Contains(g.tags, old) {
			continue
		}
		next := []string{}
		for _, k := range g.tags {
			switch {
			case k != old:
				next = append(next, k)
			case new != nil && *new != "":
				next = append(next, *new)
			}
		}
		raw, _ := json.Marshal(next)
		if _, err := tx.Exec(ctx, `UPDATE game_session SET default_tags = $2 WHERE id = $1`, g.id, string(raw)); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) tagRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /scenarios/{scenario_id}/tags", s.listTags)
	mux.HandleFunc("POST /scenarios/{scenario_id}/tags", s.createTag)
	mux.HandleFunc("POST /scenarios/{scenario_id}/tags/import-from-entities", s.importTags)
	mux.HandleFunc("PATCH /scenarios/{scenario_id}/tags/{tag_id}", s.updateTag)
	mux.HandleFunc("DELETE /scenarios/{scenario_id}/tags/{tag_id}", s.deleteTag)
}

func (s *Server) listTags(w http.ResponseWriter, r *http.Request) {
	_, sc, err := s.ScenarioRead(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	rows, err := s.DB.Query(r.Context(), `SELECT `+tagColumns+` FROM scenario_tag WHERE scenario_id = $1 ORDER BY key`, sc.ID)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	out, err := collectTags(rows)
	s.answer(w, r, out, err)
}

func (s *Server) createTag(w http.ResponseWriter, r *http.Request) {
	e, err := s.ScenarioEdit(w, r, PermEditPartial)
	defer e.Release()
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	b, err := ReadBody(r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	b.Required("key")
	b.Required("label")
	key, label := b.Str("key", false), b.Str("label", false)
	description, color := b.Str("description", true), b.Str("color", true)
	if raw, ok := b.fields["kind"]; ok && isNull(raw) {
		b.bad("kind", "literal_error", "Input should be 'manual' or 'front'")
	}
	kind := b.Choice("kind", "manual", "front")
	if err := b.Err(); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	if kind != nil && *kind == "front" {
		s.answer(w, r, nil, failure{status: http.StatusBadRequest, detail: "front tags are created with Front"})
		return
	}
	ctx := r.Context()
	out, err := inTx(ctx, s, func(tx pgx.Tx) (tagOut, error) {
		desired := *key
		if desired == "" {
			desired = *label
		}
		k, err := uniqueTagKey(ctx, tx, e.Scenario.ID, desired)
		if err != nil {
			return tagOut{}, err
		}
		l := *label
		if l == "" {
			l = k
		}
		if l = pyStrip(l); l == "" {
			l = k
		}
		id := uuid.New()
		if _, err := tx.Exec(ctx, `INSERT INTO scenario_tag (id, scenario_id, key, label, description, color, kind)
			VALUES ($1, $2, $3, $4, $5, $6, 'manual')`, id, e.Scenario.ID, k, l, description, color); err != nil {
			return tagOut{}, err
		}
		if err := TouchEdited(ctx, tx, e.Scenario.ID); err != nil {
			return tagOut{}, err
		}
		return s.tag(ctx, tx, e.Scenario.ID, id)
	})
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	write(w, http.StatusCreated, out)
}

func (s *Server) importTags(w http.ResponseWriter, r *http.Request) {
	e, err := s.ScenarioEdit(w, r, PermEditPartial)
	defer e.Release()
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	out, err := inTx(ctx, s, func(tx pgx.Tx) ([]tagOut, error) {
		rows, err := tx.Query(ctx, `SELECT `+tagColumns+` FROM scenario_tag WHERE scenario_id = $1`, e.Scenario.ID)
		if err != nil {
			return nil, err
		}
		existing, err := collectTags(rows)
		if err != nil {
			return nil, err
		}
		known := map[string]bool{}
		for _, t := range existing {
			known[t.Key] = true
		}
		found := map[string]bool{}
		for _, table := range taggedTables {
			var keys []string
			// str(t) у Python: строки как есть, остальное — их JSON (числа совпадают).
			if err := tx.QueryRow(ctx, `SELECT coalesce(array_agg(DISTINCT CASE WHEN json_typeof(t) = 'string'
				THEN t #>> '{}' ELSE t::text END), '{}') FROM `+table+`, json_array_elements(tags) t
				WHERE `+inScenario(table)+` AND json_typeof(tags) = 'array'`, e.Scenario.ID).Scan(&keys); err != nil {
				return nil, err
			}
			for _, k := range keys {
				found[k] = true
			}
		}
		keys := make([]string, 0, len(found))
		for k := range found {
			keys = append(keys, k)
		}
		sort.Strings(keys) // байты UTF-8 идут в порядке кодовых точек, как sorted() у Python
		made := false
		for _, k := range keys {
			if k == "" || known[k] || strings.HasPrefix(k, "front_") || strings.HasPrefix(k, "loc:") {
				continue
			}
			t, err := scanTag(tx.QueryRow(ctx, `INSERT INTO scenario_tag (id, scenario_id, key, label, kind)
				VALUES ($1, $2, $3, $3, 'manual') RETURNING `+tagColumns, uuid.New(), e.Scenario.ID, k))
			if err != nil {
				return nil, err
			}
			existing = append(existing, t)
			known[k], made = true, true
		}
		if made {
			if err := TouchEdited(ctx, tx, e.Scenario.ID); err != nil {
				return nil, err
			}
		}
		return existing, nil
	})
	s.answer(w, r, out, err)
}

func (s *Server) updateTag(w http.ResponseWriter, r *http.Request) {
	e, err := s.ScenarioEdit(w, r, PermEditPartial)
	defer e.Release()
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	id, err := PathID(r, "tag_id")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	b, err := ReadBody(r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	key, label := b.Str("key", true), b.Str("label", true)
	description, color := b.Str("description", true), b.Str("color", true)
	if err := b.Err(); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	out, err := inTx(ctx, s, func(tx pgx.Tx) (tagOut, error) {
		t, err := s.tag(ctx, tx, e.Scenario.ID, id)
		if err != nil {
			return t, err
		}
		if t.Kind == "front" && key != nil && *key != t.Key {
			return t, failure{status: http.StatusBadRequest, detail: "Cannot rename front tag key"}
		}
		if key != nil && *key != "" {
			if next := slugKey(*key); next != t.Key {
				var clash bool
				if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM scenario_tag WHERE scenario_id = $1
					AND key = $2 AND id <> $3)`, e.Scenario.ID, next, id).Scan(&clash); err != nil {
					return t, err
				}
				if clash {
					return t, failure{status: http.StatusBadRequest, detail: "Tag key already exists"}
				}
				old := t.Key
				t.Key = next
				if err := retag(ctx, tx, e.Scenario.ID, old, &next); err != nil {
					return t, err
				}
			}
		}
		if label != nil {
			t.Label = *label
		}
		if b.Has("description") {
			t.Description = description
		}
		if b.Has("color") {
			t.Color = color
		}
		if _, err := tx.Exec(ctx, `UPDATE scenario_tag SET key = $2, label = $3, description = $4, color = $5
			WHERE id = $1`, id, t.Key, t.Label, t.Description, t.Color); err != nil {
			return t, err
		}
		if err := TouchEdited(ctx, tx, e.Scenario.ID); err != nil {
			return t, err
		}
		return s.tag(ctx, tx, e.Scenario.ID, id)
	})
	s.answer(w, r, out, err)
}

func (s *Server) deleteTag(w http.ResponseWriter, r *http.Request) {
	e, err := s.ScenarioEdit(w, r, PermEditPartial)
	defer e.Release()
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	id, err := PathID(r, "tag_id")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	_, err = inTx(ctx, s, func(tx pgx.Tx) (struct{}, error) {
		t, err := s.tag(ctx, tx, e.Scenario.ID, id)
		if err != nil {
			return struct{}{}, err
		}
		if t.Kind == "front" {
			return struct{}{}, failure{status: http.StatusBadRequest, detail: "Delete the Front to remove its tag"}
		}
		if _, err := tx.Exec(ctx, `DELETE FROM scenario_tag WHERE id = $1`, id); err != nil {
			return struct{}{}, err
		}
		if err := retag(ctx, tx, e.Scenario.ID, t.Key, nil); err != nil {
			return struct{}{}, err
		}
		return struct{}{}, TouchEdited(ctx, tx, e.Scenario.ID)
	})
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// pyStrip — str.strip() у Python: пробельные символы Юникода с обоих концов.
func pyStrip(s string) string { return strings.TrimSpace(s) }
