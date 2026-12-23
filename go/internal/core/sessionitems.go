package core

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Предметы из-за стола (item_manager.py): мастер перекладывает предмет персонажу, НПС или на
// локацию, игрок бросает свой предмет в сцену и подбирает лежащий в ней. Python делает это
// несколькими записями подряд, Go — в том же порядке: сцены, владение, журнал.

func parseItemAction(b *Body) (wsAction, bool) {
	role, kind, ok := actionBase(b)
	if !ok {
		return wsAction{}, false
	}
	m := sceneMsg{b}
	var act wsAction
	switch {
	case role == "master" && kind == "move_item":
		act, ok = parseMoveItem(m)
	case role == "player" && (kind == "drop_item" || kind == "take_item"):
		act, ok = parsePlayerItem(m, kind)
	default:
		// move_item игрока Python не выполняет — пусть отвечает он.
		return wsAction{}, false
	}
	if !ok || b.Err() != nil {
		return wsAction{}, false
	}
	return act, true
}

// itemHolder — _find_item_anywhere: свободный предмет сценария, предмет персонажа сценария или его НПС.
// kind пустой — предмета в мире стола нет.
func itemHolder(ctx context.Context, tx pgx.Tx, w *liveWorld, item uuid.UUID) (string, uuid.UUID, error) {
	var free bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM game_item g WHERE g.id = $1 AND g.scenario_id = $2
			AND NOT EXISTS (SELECT 1 FROM item_ownership o WHERE o.item_id = g.id)
			AND NOT EXISTS (SELECT 1 FROM inventory_item l WHERE l.item_id = g.id))`, item, w.scenario).Scan(&free); err != nil {
		return "", uuid.Nil, err
	}
	if free {
		return "free", uuid.Nil, nil
	}
	// owned_items персонажа и НПС: предметы его контейнеров и прежнее владение.
	for _, q := range []struct{ kind, sql string }{
		{"character", `SELECT c.character_id FROM character_scenario c WHERE c.scenario_id = $2 AND (
				EXISTS (SELECT 1 FROM inventory_item l JOIN inventory i ON i.id = l.inventory_id
					WHERE l.item_id = $1 AND i.character_id = c.character_id)
				OR EXISTS (SELECT 1 FROM item_ownership o WHERE o.item_id = $1 AND o.character_id = c.character_id))
			ORDER BY c.ctid LIMIT 1`},
		{"npc", `SELECT n.id FROM npc n WHERE n.scenario_id = $2 AND (
				EXISTS (SELECT 1 FROM inventory_item l JOIN inventory i ON i.id = l.inventory_id
					WHERE l.item_id = $1 AND i.npc_id = n.id)
				OR EXISTS (SELECT 1 FROM item_ownership o WHERE o.item_id = $1 AND o.npc_id = n.id))
			ORDER BY n.ctid LIMIT 1`},
	} {
		var owner uuid.UUID
		err := tx.QueryRow(ctx, q.sql, item, w.scenario).Scan(&owner)
		if err == nil {
			return q.kind, owner, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return "", uuid.Nil, err
		}
	}
	return "", uuid.Nil, nil
}

// transferItem — transfer_item_ownership: в основной контейнер персонажа или НПС, иначе свободным.
func transferItem(ctx context.Context, tx pgx.Tx, item uuid.UUID, character, npc *uuid.UUID) error {
	var scenario *uuid.UUID
	if err := tx.QueryRow(ctx, `SELECT scenario_id FROM game_item WHERE id = $1`, item).Scan(&scenario); err != nil {
		return err // предмета нет: у Python 404 из сокета — упавшее действие
	}
	column, owner := "", uuid.Nil
	switch {
	case character != nil:
		column, owner = "character_id", *character
	case npc != nil:
		column, owner = "npc_id", *npc
	default:
		return releaseItem(ctx, tx, item)
	}
	box, err := defaultContainer(ctx, tx, scenario, column, owner)
	if err != nil {
		return err
	}
	_, err = placeItem(ctx, tx, item, box, nil, nil)
	return err
}

// addItemLog — add_log(LogItemMove): строка журнала стола в конец списка.
func (s *Server) addItemLog(ctx context.Context, w *liveWorld, user, item uuid.UUID) error {
	_, err := inTx(ctx, s, func(tx pgx.Tx) (bool, error) {
		var count int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM session_log_line WHERE session_id = $1`, w.session).Scan(&count); err != nil {
			return false, err
		}
		id := uuid.New()
		raw := func(v any) json.RawMessage { out, _ := json.Marshal(v); return out }
		null := json.RawMessage("null")
		body := ordered{}.with("id", raw(id)).with("dt", raw(pyTime(time.Now()))).with("user_id", raw(user)).
			with("log_type", raw("item_move")).with("item_id", raw(item)).
			with("from_character_id", null).with("from_npc_id", null).with("from_location_id", null).
			with("to_character_id", null).with("to_npc_id", null).with("to_location_id", null).
			with("_position", raw(count))
		text, err := body.MarshalJSON()
		if err != nil {
			return false, err
		}
		_, err = tx.Exec(ctx, `INSERT INTO session_log_line (id, session_id, body) VALUES ($1, $2, $3::text::json)`,
			id, w.session, string(text))
		return err == nil, err
	})
	if err != nil {
		return err
	}
	// set_field("logs"): журнал документа Redis пуст, им владеет база.
	_ = s.Redis.Do(ctx, "JSON.SET", sessionKey(w.session, w.launched), ".logs", "[]").Err()
	return nil
}

// dropFromScenes — _remove_item_from_any_scene: без пересчёта ходов, сцены пишутся, только если предмет там был.
func (s *Server) dropFromScenes(ctx context.Context, w *liveWorld, item uuid.UUID, extra *[]string) error {
	_, err := s.runScenes(ctx, w, func(ctx context.Context, sw *sceneWork) (bool, error) {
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
	return err
}

// itemToScene — move_to_scene(private=False) для предмета: в открытую часть сцены с пересчётом ходов.
func (s *Server) itemToScene(ctx context.Context, w *liveWorld, scene func([]*sceneInner) *sceneInner, item uuid.UUID,
	extra *[]string) error {
	_, err := s.runScenes(ctx, w, func(ctx context.Context, sw *sceneWork) (bool, error) {
		sc := scene(sw.scenes)
		if sc == nil {
			return false, nil
		}
		if sc.Public == nil {
			sc.Public = newSide()
		}
		if sc.Private == nil {
			sc.Private = newSide()
		}
		if slices.Contains(sc.Public.ItemIDs, item) {
			return false, nil
		}
		sc.Public.ItemIDs = append(slices.Clone(sc.Public.ItemIDs), item)
		return true, sw.recompute(ctx, sc)
	}, extra)
	return err
}

func parseMoveItem(m sceneMsg) (wsAction, bool) {
	item, ok := m.id("item_id")
	character, okC := m.optID("to_character_id")
	npc, okN := m.optID("to_npc_id")
	location, okL := m.optID("to_location_id")
	if !ok || !okC || !okN || !okL {
		return wsAction{}, false
	}
	fields := []string{"items", "characters", "npcs", "scenes", "logs"}
	switch {
	case character != nil:
		fields = []string{"items", "characters", "scenes", "logs"}
	case npc != nil:
		fields = []string{"items", "npcs", "scenes", "logs"}
	}
	extra := &[]string{}
	return wsAction{role: "master", kind: "move_item", fields: fields, scenes: true, logs: true, extra: extra,
		run: func(ctx context.Context, s *Server, w *liveWorld, u User) (bool, error) {
			// Мастеру можно всё: у персонажа и у НПС предмет он забирает сам.
			found, err := inTx(ctx, s, func(tx pgx.Tx) (bool, error) {
				kind, _, err := itemHolder(ctx, tx, w, item)
				return kind != "", err
			})
			if err != nil || !found {
				return false, err
			}
			if err := s.dropFromScenes(ctx, w, item, extra); err != nil {
				return false, err
			}
			if _, err := inTx(ctx, s, func(tx pgx.Tx) (bool, error) {
				return true, transferItem(ctx, tx, item, character, npc)
			}); err != nil {
				return false, err
			}
			if character == nil && npc == nil && location != nil {
				at := func(list []*sceneInner) *sceneInner {
					for _, sc := range list {
						if sc.LocationID == *location {
							return sc
						}
					}
					return nil
				}
				if err := s.itemToScene(ctx, w, at, item, extra); err != nil {
					return false, err
				}
			}
			return true, s.addItemLog(ctx, w, u.ID, item)
		}}, true
}

// playerCharacter — player.character_id того, кто прислал сообщение, если персонаж в сценарии.
func playerCharacter(ctx context.Context, tx pgx.Tx, w *liveWorld, user uuid.UUID) (*uuid.UUID, error) {
	for _, p := range w.players {
		if p.user == nil {
			return nil, errors.New("игрок стола без пользователя") // у Python str(p.user.id) падает
		}
		if *p.user != user {
			continue
		}
		if p.characterID == nil {
			return nil, nil
		}
		var in bool
		err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM character_scenario WHERE scenario_id = $1 AND character_id = $2)`,
			w.scenario, *p.characterID).Scan(&in)
		if err != nil || !in {
			return nil, err
		}
		return p.characterID, nil
	}
	return nil, nil
}

// sceneOf — первая сцена, где стоит персонаж.
func sceneOf(character uuid.UUID) func([]*sceneInner) *sceneInner {
	return func(list []*sceneInner) *sceneInner {
		for _, sc := range list {
			if slices.Contains(sc.CharacterIDs, character) {
				return sc
			}
		}
		return nil
	}
}

func parsePlayerItem(m sceneMsg, kind string) (wsAction, bool) {
	item, ok := m.id("item_id")
	if !ok {
		return wsAction{}, false
	}
	extra := &[]string{}
	act := wsAction{role: "player", kind: kind, fields: []string{"items", "characters", "scenes", "logs"},
		scenes: true, logs: true, extra: extra}
	if kind == "drop_item" {
		act.run = func(ctx context.Context, s *Server, w *liveWorld, u User) (bool, error) {
			var character uuid.UUID
			dropped, err := inTx(ctx, s, func(tx pgx.Tx) (bool, error) {
				ch, err := playerCharacter(ctx, tx, w, u.ID)
				if err != nil || ch == nil {
					return false, err
				}
				// Предмет должен быть среди owned_items этого персонажа.
				var owns bool
				if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM inventory_item l JOIN inventory i ON i.id = l.inventory_id
						WHERE l.item_id = $1 AND i.character_id = $2)
					OR EXISTS (SELECT 1 FROM item_ownership o WHERE o.item_id = $1 AND o.character_id = $2)`,
					item, *ch).Scan(&owns); err != nil || !owns {
					return false, err
				}
				character = *ch
				return true, releaseItem(ctx, tx, item)
			})
			if err != nil || !dropped {
				return false, err
			}
			scenes, err := inTx(ctx, s, func(tx pgx.Tx) ([]*sceneInner, error) { return s.sceneRows(ctx, tx, w.session) })
			if err != nil {
				return false, err
			}
			if sceneOf(character)(scenes) != nil {
				if err := s.itemToScene(ctx, w, sceneOf(character), item, extra); err != nil {
					return false, err
				}
				// Брошенный в открытую часть предмет игроки «видели», даже если он уже лежал там.
				w.ids["game_item"] = append(w.ids["game_item"], item)
				if _, err := inTx(ctx, s, func(tx pgx.Tx) (bool, error) {
					return true, s.addSeen(ctx, tx, w, []uuid.UUID{item})
				}); err != nil {
					s.Log.Error("drop_item: «видели» не записано", "item", item, "err", err)
				}
			}
			return true, s.addItemLog(ctx, w, u.ID, item)
		}
		return act, true
	}
	act.run = func(ctx context.Context, s *Server, w *liveWorld, u User) (bool, error) {
		var scene uuid.UUID
		taken, err := inTx(ctx, s, func(tx pgx.Tx) (bool, error) {
			ch, err := playerCharacter(ctx, tx, w, u.ID)
			if err != nil || ch == nil {
				return false, err
			}
			holder, _, err := itemHolder(ctx, tx, w, item)
			if err != nil || holder != "free" {
				return false, err
			}
			scenes, err := s.sceneRows(ctx, tx, w.session)
			if err != nil {
				return false, err
			}
			sc := sceneOf(*ch)(scenes)
			// Строго: предмет лежит в открытой части сцены персонажа.
			if sc == nil || sc.Public == nil || !slices.Contains(sc.Public.ItemIDs, item) {
				return false, nil
			}
			scene = sc.ID
			return true, transferItem(ctx, tx, item, ch, nil)
		})
		if err != nil || !taken {
			return false, err
		}
		// move_out_scene: из обеих частей сцены, с пересчётом ходов.
		if _, err := s.runScenes(ctx, w, func(ctx context.Context, sw *sceneWork) (bool, error) {
			sc := sw.find(scene)
			if sc == nil {
				return false, nil
			}
			changed := false
			for _, side := range []*sceneSide{sc.Public, sc.Private} {
				if side != nil && slices.Contains(side.ItemIDs, item) {
					side.ItemIDs = withoutID(side.ItemIDs, item)
					changed = true
				}
			}
			if !changed {
				return false, nil
			}
			if sc.Public == nil {
				sc.Public = newSide()
			}
			if sc.Private == nil {
				sc.Private = newSide()
			}
			return true, sw.recompute(ctx, sc)
		}, extra); err != nil {
			return false, err
		}
		return true, s.addItemLog(ctx, w, u.ID, item)
	}
	return act, true
}
