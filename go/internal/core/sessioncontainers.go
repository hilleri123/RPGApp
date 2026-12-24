package core

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Контейнеры из-за стола (container_manager.py): мастер заводит, правит и удаляет контейнеры,
// мастер и игрок перекладывают предметы. ContainerError у Python — простой отказ без failed.

func parseContainerAction(b *Body) (wsAction, bool) {
	role, kind, ok := actionBase(b)
	if !ok {
		return wsAction{}, false
	}
	m := sceneMsg{b}
	var act wsAction
	switch {
	case kind == "move_to_container" && (role == "master" || role == "player"):
		act, ok = parseMoveToContainer(m, role)
	case role != "master":
		return wsAction{}, false
	case kind == "create_container":
		act, ok = parseCreateContainer(m)
	case kind == "update_container":
		act, ok = parseUpdateContainer(m)
	case kind == "delete_container":
		act, ok = parseDeleteContainer(m)
	default:
		return wsAction{}, false
	}
	if !ok || b.Err() != nil {
		return wsAction{}, false
	}
	return act, true
}

// refused — ContainerError из помощников инвентаря становится отказом.
func refused(err error) (bool, error) {
	var f failure
	if errors.As(err, &f) && f.status == http.StatusBadRequest {
		return false, nil
	}
	return err == nil, err
}

// plainBool — bool с умолчанием у pydantic: null и прочее сомнительное отдаём Python.
func plainBool(b *Body, name string) (bool, bool) {
	if !b.Has(name) {
		return false, true
	}
	// bool у pydantic нестрогий: "yes", 1 — тоже да; null полю без Optional не годится.
	if raw := b.Raw(name); raw == nil || isNull(raw) {
		return false, false
	}
	v := b.LaxBool(name)
	if v == nil {
		return false, false
	}
	return *v, true
}

func parseCreateContainer(m sceneMsg) (wsAction, bool) {
	name := ""
	if m.b.Has("name") {
		v, ok := reqStr(m.b, "name")
		if !ok {
			return wsAction{}, false
		}
		name = v
	}
	character, okC := m.optID("character_id")
	npc, okN := m.optID("npc_id")
	open, okO := plainBool(m.b, "open_to_players")
	if !okC || !okN || !okO {
		return wsAction{}, false
	}
	title := pyStrip(name)
	if title == "" {
		title = "Контейнер"
	}
	return entityAction("create_container", containersFields,
		func(ctx context.Context, tx pgx.Tx, w *liveWorld) (bool, error) {
			// Владелец в сценарии не проверяется, как и у Python.
			if character != nil && npc != nil {
				return false, nil
			}
			owned := character != nil || npc != nil
			if character != nil {
				if _, err := defaultContainer(ctx, tx, &w.scenario, "character_id", *character); err != nil {
					return false, err
				}
			}
			if npc != nil {
				if _, err := defaultContainer(ctx, tx, &w.scenario, "npc_id", *npc); err != nil {
					return false, err
				}
			}
			_, err := tx.Exec(ctx, `INSERT INTO inventory (id, scenario_id, name, character_id, npc_id, data, open_to_players,
					is_default, sort_order, membership_token, version, changed_at)
				VALUES ($1, $2, $3, $4, $5, '{}', $6, false, 0, $7, 1, now())`,
				uuid.New(), w.scenario, title, character, npc, open && !owned, uuid.New())
			return err == nil, err
		}), true
}

func parseUpdateContainer(m sceneMsg) (wsAction, bool) {
	container, ok := m.id("container_id")
	if !ok {
		return wsAction{}, false
	}
	name := m.b.Str("name", true)
	open := (*bool)(nil)
	if raw := m.b.Raw("open_to_players"); raw != nil && !isNull(raw) {
		if open = m.b.LaxBool("open_to_players"); open == nil {
			return wsAction{}, false
		}
	}
	var data json.RawMessage
	if raw := m.b.Raw("data"); raw != nil && !isNull(raw) {
		text := strings.TrimSpace(string(raw))
		if !strings.HasPrefix(text, "{") || !json.Valid([]byte(text)) {
			return wsAction{}, false
		}
		data = json.RawMessage(text)
	}
	var title *string
	if name != nil {
		if t := pyStrip(*name); t != "" {
			title = &t
		}
	}
	return wsAction{role: "master", kind: "update_container", fields: containersFields,
		run: func(ctx context.Context, s *Server, w *liveWorld, _ User) (bool, error) {
			var saved *string
			if data != nil {
				text := s.checkedContainerData(ctx, w.rule, data)
				saved = &text
			}
			return inTx(ctx, s, func(tx pgx.Tx) (bool, error) {
				// db.get: контейнер любого сценария. Одна строка — одна правка версии, как один flush.
				tag, err := tx.Exec(ctx, `UPDATE inventory SET name = coalesce($2, name),
						open_to_players = CASE WHEN $3::bool IS NOT NULL AND character_id IS NULL AND npc_id IS NULL
							THEN $3::bool ELSE open_to_players END,
						data = CASE WHEN $4::text IS NOT NULL AND data::jsonb IS DISTINCT FROM $4::text::jsonb
							THEN $4::text::json ELSE data END
					WHERE id = $1`, container, title, open, saved)
				if err != nil {
					return false, err
				}
				return tag.RowsAffected() > 0, nil
			})
		}}, true
}

// checkedContainerData — _validated_container_data: правила не ответили или отказали — data как прислали.
func (s *Server) checkedContainerData(ctx context.Context, rule string, data json.RawMessage) string {
	var res struct {
		OK     bool `json:"ok"`
		Result *struct {
			Data json.RawMessage `json:"data"`
		} `json:"result"`
	}
	err := s.Rules.Ask(ctx, "/card", map[string]any{"system": rule, "kind": "validate", "entity": "container",
		"data": data, "tags": []string{}}, &res)
	if err != nil {
		s.Log.Warn("контейнер: правила не проверили data", "err", err)
		return string(data)
	}
	if res.OK && res.Result != nil {
		if t := strings.TrimSpace(string(res.Result.Data)); strings.HasPrefix(t, "{") {
			return t
		}
	}
	return string(data)
}

func parseDeleteContainer(m sceneMsg) (wsAction, bool) {
	container, ok := m.id("container_id")
	if !ok {
		return wsAction{}, false
	}
	return entityAction("delete_container", []string{"characters", "npcs", "items"},
		func(ctx context.Context, tx pgx.Tx, _ *liveWorld) (bool, error) {
			return refused(dropContainer(ctx, tx, container))
		}), true
}

type containerFacts struct {
	scenario, character, npc *uuid.UUID
	open                     bool
}

func containerFactsOf(ctx context.Context, tx pgx.Tx, id uuid.UUID) (*containerFacts, error) {
	var c containerFacts
	err := tx.QueryRow(ctx, `SELECT scenario_id, character_id, npc_id, open_to_players FROM inventory WHERE id = $1`, id).
		Scan(&c.scenario, &c.character, &c.npc, &c.open)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return &c, err
}

// playerCanUse — _player_can_use: контейнеры своего персонажа и открытые общие контейнеры этой игры.
func playerCanUse(w *liveWorld, user uuid.UUID, c *containerFacts) bool {
	switch {
	case c == nil:
		return false
	case c.character != nil:
		return w.charactersOf(user)[*c.character]
	case c.npc != nil:
		return false
	}
	if !c.open || c.scenario == nil {
		return false
	}
	return *c.scenario == w.scenario || w.launched != nil && *c.scenario == *w.launched
}

func parseMoveToContainer(m sceneMsg, role string) (wsAction, bool) {
	item, okI := m.id("item_id")
	target, okT := m.id("to_container_id")
	qty := m.b.IntOrNil("qty")
	if !okI || !okT {
		return wsAction{}, false
	}
	extra := &[]string{}
	return wsAction{role: role, kind: "move_to_container", fields: []string{"characters", "npcs", "items", "scenes"},
		scenes: true, extra: extra,
		run: func(ctx context.Context, s *Server, w *liveWorld, u User) (bool, error) {
			moved, err := inTx(ctx, s, func(tx pgx.Tx) (bool, error) {
				to, err := containerFactsOf(ctx, tx, target)
				if err != nil || to == nil {
					return false, err
				}
				if role == "player" {
					// Игрок не берёт предметы со сцены и не отдаёт в чужие контейнеры.
					link, err := linkOf(ctx, tx, item)
					if err != nil || link == nil {
						return false, err
					}
					from, err := containerFactsOf(ctx, tx, link.inventory)
					if err != nil {
						return false, err
					}
					if !playerCanUse(w, u.ID, from) || !playerCanUse(w, u.ID, to) {
						return false, nil
					}
				}
				return refused(moveItem(ctx, tx, item, target, qty))
			})
			if err != nil || !moved {
				return false, err
			}
			// _remove_item_from_any_scene — следом, своей записью; сцены пишутся, только если предмет там был.
			_, err = s.runScenes(ctx, w, func(ctx context.Context, sw *sceneWork) (bool, error) {
				changed := false
				for _, sc := range sw.scenes {
					for _, side := range []*sceneSide{sc.Public, sc.Private} {
						if side != nil && slices.Contains(side.ItemIDs, item) {
							side.ItemIDs = withoutID(side.ItemIDs, item)
							changed = true
						}
					}
				}
				return changed, nil
			}, extra)
			return true, err
		}}, true
}
