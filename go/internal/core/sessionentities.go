package core

import (
	"context"
	"encoding/json"
	"errors"
	"slices"

	"github.com/jackc/pgx/v5"
)

// Правки объектов сценария из-за стола: видимость полигона карты, скрытая локация, мёртвый НПС
// (location_manager.change_polygon_visibility, toggle_location_hidden; npc_manager.make_npc_dead).

func parseEntityAction(b *Body) (wsAction, bool) {
	role, kind, ok := actionBase(b)
	if !ok || role != "master" {
		return wsAction{}, false
	}
	m := sceneMsg{b}
	var act wsAction
	switch kind {
	case "set_location_check":
		act, ok = parsePolygonCheck(m)
	case "toggle_location_hidden":
		act, ok = parseLocationHidden(m)
	case "make_npc_dead":
		act, ok = parseNPCDead(m)
	default:
		return wsAction{}, false
	}
	if !ok || b.Err() != nil {
		return wsAction{}, false
	}
	return act, true
}

// entityAction — действие мастера одной транзакцией над строками сценария.
func entityAction(kind string, fields []string, run func(ctx context.Context, tx pgx.Tx, w *liveWorld) (bool, error)) wsAction {
	return wsAction{role: "master", kind: kind, fields: fields,
		run: func(ctx context.Context, s *Server, w *liveWorld, _ User) (bool, error) {
			return inTx(ctx, s, func(tx pgx.Tx) (bool, error) { return run(ctx, tx, w) })
		}}
}

func parsePolygonCheck(m sceneMsg) (wsAction, bool) {
	_, okL := m.id("location_id")
	polygon, ok := m.id("polygon_id")
	visible := m.b.LaxBool("is_visible")
	if !ok || !okL || visible == nil {
		return wsAction{}, false
	}
	return entityAction("set_location_check", []string{"locations", "scenes"},
		func(ctx context.Context, tx pgx.Tx, w *liveWorld) (bool, error) {
			// Полигон ищется среди карт локаций стола, а location_id сообщения не проверяется.
			var found bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM map_object_polygon p
				JOIN location l ON l.id = p.source_location_id WHERE p.id = $1 AND l.scenario_id = $2)`,
				polygon, w.scenario).Scan(&found); err != nil || !found {
				return false, err
			}
			// SQLAlchemy пишет строку, только если значение другое: иначе триггер дёрнул бы журнал.
			_, err := tx.Exec(ctx, `UPDATE map_object_polygon SET is_shown = $2 WHERE id = $1
				AND is_shown IS DISTINCT FROM $2`, polygon, *visible)
			return err == nil, err
		}), true
}

// jsonTags — теги из колонки JSON: list(tags or []).
func jsonTags(raw *string) ([]string, error) {
	out := []string{}
	if raw == nil || !truthyJSON(*raw) {
		return out, nil
	}
	if err := json.Unmarshal([]byte(*raw), &out); err != nil {
		return nil, err
	}
	return out, nil
}

func parseLocationHidden(m sceneMsg) (wsAction, bool) {
	location, ok := m.id("location_id")
	hidden := m.b.LaxBool("hidden")
	if !ok || hidden == nil {
		return wsAction{}, false
	}
	return entityAction("toggle_location_hidden", []string{"locations"},
		func(ctx context.Context, tx pgx.Tx, w *liveWorld) (bool, error) {
			var raw *string
			err := tx.QueryRow(ctx, `SELECT tags::text FROM location WHERE id = $1 AND scenario_id = $2 FOR UPDATE`,
				location, w.scenario).Scan(&raw)
			if errors.Is(err, pgx.ErrNoRows) {
				return false, nil
			}
			if err != nil {
				return false, err
			}
			before, err := jsonTags(raw)
			if err != nil {
				return false, err
			}
			tags := slices.Clone(before)
			switch i := slices.Index(tags, "hidden"); {
			case *hidden && i < 0:
				tags = append(tags, "hidden")
			case !*hidden && i >= 0:
				tags = slices.Delete(tags, i, i+1)
			}
			// set_field("locations") пишет теги, только если список стал другим.
			if slices.Equal(tags, before) {
				return true, nil
			}
			text, _ := json.Marshal(tags)
			if _, err := tx.Exec(ctx, `UPDATE location SET tags = $2::text::json WHERE id = $1`, location, string(text)); err != nil {
				return false, err
			}
			return true, FrontTags(ctx, tx, w.scenario, FrontLocation, location, before, tags)
		}), true
}

func parseNPCDead(m sceneMsg) (wsAction, bool) {
	npc, ok := m.id("npc_id")
	dead := m.b.LaxBool("is_dead")
	if !ok || dead == nil {
		return wsAction{}, false
	}
	return entityAction("make_npc_dead", []string{"npcs"},
		func(ctx context.Context, tx pgx.Tx, w *liveWorld) (bool, error) {
			var raw *string
			err := tx.QueryRow(ctx, `SELECT tags::text FROM npc WHERE id = $1 AND scenario_id = $2 FOR UPDATE`,
				npc, w.scenario).Scan(&raw)
			if errors.Is(err, pgx.ErrNoRows) {
				return false, nil
			}
			if err != nil {
				return false, err
			}
			before, err := jsonTags(raw)
			if err != nil {
				return false, err
			}
			tags := []string{}
			for _, t := range before {
				if t != "dead" {
					tags = append(tags, t)
				}
			}
			if *dead {
				tags = append(tags, "dead")
			}
			if !slices.Equal(tags, before) || raw == nil || *raw == "null" {
				text, _ := json.Marshal(tags)
				if _, err := tx.Exec(ctx, `UPDATE npc SET tags = $2::text::json WHERE id = $1`, npc, string(text)); err != nil {
					return false, err
				}
				if err := FrontTags(ctx, tx, w.scenario, FrontNPC, npc, before, tags); err != nil {
					return false, err
				}
			}
			// set_field("npcs") переписывает всех НПС дампом NPCOut: data без значения становится {}.
			_, err = tx.Exec(ctx, `UPDATE npc SET data = '{}'::json WHERE scenario_id = $1
				AND (data IS NULL OR data::text = 'null')`, w.scenario)
			return err == nil, err
		}), true
}
