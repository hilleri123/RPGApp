package core

import (
	"context"
	"encoding/json"
	"errors"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Препятствия из-за стола (obstacle_manager.py: create_obstacle, update_obstacle): правила
// проверяют карточку, препятствие встаёт в общий список и в закрытую часть сцены.

// wsObstacle — dict(obstacle or {}) из сообщения, с теми же умолчаниями, что у Python.
type wsObstacle struct {
	id         *uuid.UUID
	name       string
	dfm, dfp   json.RawMessage
	data, tags json.RawMessage
	force      bool
}

// readObstacle разбирает препятствие сообщения. false — разбирать сомнительно, пусть ответит Python.
func readObstacle(raw json.RawMessage) (wsObstacle, bool) {
	in := wsObstacle{dfm: json.RawMessage("null"), dfp: json.RawMessage("null"),
		data: json.RawMessage("{}"), tags: json.RawMessage("[]")}
	if !rawTruthy(raw) {
		return in, true
	}
	text := string(raw)
	o := parseOrdered(&text)
	if o == nil {
		return in, false // dict() от списка пар или строки — пусть решает Python
	}
	if v := o.get("id"); rawTruthy(v) {
		var s string
		if json.Unmarshal(v, &s) != nil {
			return in, false
		}
		id, ok := pyUUID(s)
		if !ok {
			return in, false
		}
		in.id = &id
	}
	if v := o.get("name"); rawTruthy(v) {
		if json.Unmarshal(v, &in.name) != nil {
			return in, false
		}
	}
	for _, f := range []struct {
		key string
		out *json.RawMessage
	}{{"description_for_master", &in.dfm}, {"description_for_players", &in.dfp}} {
		v := o.get(f.key)
		if v == nil || isNull(v) {
			continue
		}
		var s string
		if json.Unmarshal(v, &s) != nil {
			return in, false
		}
		*f.out = v
	}
	if v := o.get("data"); rawTruthy(v) {
		in.data = v
	}
	if v := o.get("tags"); rawTruthy(v) {
		in.tags = v
	}
	in.force = rawTruthy(o.get("force"))
	return in, true
}

func parseObstacleAction(b *Body) (wsAction, bool) {
	role, kind, ok := actionBase(b)
	if !ok || role != "master" || kind != "create_obstacle" && kind != "update_obstacle" {
		return wsAction{}, false
	}
	scene, ok := sceneMsg{b}.id("scene_id")
	if !ok || !b.Has("obstacle") {
		return wsAction{}, false
	}
	in, ok := readObstacle(b.Raw("obstacle"))
	if !ok || b.Err() != nil {
		return wsAction{}, false
	}
	create := kind == "create_obstacle"
	extra := &[]string{}
	return wsAction{role: "master", kind: kind, fields: []string{"scenes"}, scenes: true, extra: extra,
		run: func(ctx context.Context, s *Server, w *liveWorld, _ User) (bool, error) {
			if !create && in.id == nil {
				return false, nil // update_obstacle без id
			}
			ob, id, ok, err := s.checkObstacle(ctx, w, in, create)
			if err != nil || !ok {
				return false, err
			}
			return s.runScenes(ctx, w, func(ctx context.Context, sw *sceneWork) (bool, error) {
				if err := upsertObstacleRow(ctx, sw.tx, w.scenario, id, ob); err != nil {
					return false, err
				}
				// Сцены нет — препятствие всё равно попало в общий список, ответ «да».
				if sc := sw.find(scene); sc != nil {
					placeObstacle(sc, id, ob)
				}
				return true, nil
			}, extra)
		}}, true
}

// checkObstacle — validate_data и сборка ObstacleOut: name, tags, описания, data, id.
func (s *Server) checkObstacle(ctx context.Context, w *liveWorld, in wsObstacle, create bool) (ordered, uuid.UUID, bool, error) {
	var res struct {
		OK     bool `json:"ok"`
		Result *struct {
			Data json.RawMessage `json:"data"`
			Tags json.RawMessage `json:"tags"`
		} `json:"result"`
	}
	if err := s.Rules.Ask(ctx, "/card", map[string]any{"system": w.rule, "kind": "validate", "entity": "obstacle",
		"data": in.data, "tags": in.tags}, &res); err != nil {
		return nil, uuid.Nil, false, err
	}
	if !res.OK && !in.force {
		return nil, uuid.Nil, false, nil
	}
	data, rawTags := in.data, in.tags
	if res.Result != nil {
		data, rawTags = json.RawMessage("{}"), json.RawMessage("[]")
		if res.Result.Data != nil {
			data = res.Result.Data
		}
		if res.Result.Tags != nil {
			rawTags = res.Result.Tags
		}
	}
	if t := string(data); len(t) == 0 || t[0] != '{' {
		return nil, uuid.Nil, false, errBadObstacle
	}
	var tags []string
	if !isNull(rawTags) {
		if err := json.Unmarshal(rawTags, &tags); err != nil {
			return nil, uuid.Nil, false, errBadObstacle
		}
	}
	tagsText := json.RawMessage("null")
	if tags != nil || create {
		if create {
			// with_tags: теги правил и теги игры, без повторов.
			merged := []string{}
			for _, t := range append(slices.Clone(tags), w.sessionTags...) {
				if !slices.Contains(merged, t) {
					merged = append(merged, t)
				}
			}
			tags = merged
		}
		tagsText, _ = json.Marshal(tags)
	}
	id := uuid.New()
	if in.id != nil {
		id = *in.id
	}
	name, _ := json.Marshal(in.name)
	idText, _ := json.Marshal(id.String())
	ob := ordered{{"name", name}, {"tags", tagsText}, {"description_for_master", in.dfm},
		{"description_for_players", in.dfp}, {"data", data}, {"id", idText}}
	return ob, id, true, nil
}

var errBadObstacle = failure{status: 422, detail: "препятствие не разобрано"}

// upsertObstacleRow — set_field("obstacles"): строки сценария получают data и теги из списка.
// Новое препятствие строки не имеет и в базу не попадает.
func upsertObstacleRow(ctx context.Context, tx pgx.Tx, scenario, id uuid.UUID, ob ordered) error {
	// Остальные препятствия идут в список с теми же data и тегами, что в базе: их строки не меняются.
	var data, tags *string
	err := tx.QueryRow(ctx, `SELECT data::text, tags::text FROM obstacle WHERE id = $1 AND scenario_id = $2 FOR UPDATE`,
		id, scenario).Scan(&data, &tags)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	// Одной строкой, как один flush SQLAlchemy: версия растёт на единицу.
	nextData, nextTags := string(ob.get("data")), tags
	if !isNull(ob.get("tags")) {
		var next []string
		_ = json.Unmarshal(ob.get("tags"), &next)
		before, err := jsonTags(tags)
		if err != nil {
			return err
		}
		if !slices.Equal(before, next) {
			text := string(ob.get("tags"))
			nextTags = &text
		}
	}
	_, err = tx.Exec(ctx, `UPDATE obstacle SET
			data = CASE WHEN data::jsonb IS DISTINCT FROM $2::text::jsonb THEN $2::text::json ELSE data END,
			tags = $3::text::json
		WHERE id = $1 AND (data::jsonb IS DISTINCT FROM $2::text::jsonb OR tags::text IS DISTINCT FROM $3)`,
		id, nextData, nextTags)
	return err
}

// placeObstacle — _add_obstacle_to_scene: замена в закрытой части, потом в открытой, иначе — в закрытую.
func placeObstacle(sc *sceneInner, id uuid.UUID, ob ordered) {
	raw, _ := json.Marshal(ob)
	for _, side := range []*sceneSide{sc.Private, sc.Public} {
		if side == nil {
			continue
		}
		for i, cur := range side.Obstacles {
			var head struct {
				ID string `json:"id"`
			}
			if json.Unmarshal(cur, &head) == nil {
				if got, ok := pyUUID(head.ID); ok && got == id {
					side.Obstacles[i] = raw
					return
				}
			}
		}
	}
	if sc.Private == nil {
		sc.Private = newSide()
	}
	sc.Private.Obstacles = append(sc.Private.Obstacles, raw)
}
