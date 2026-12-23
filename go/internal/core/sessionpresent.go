package core

import (
	"context"
	"encoding/json"
	"errors"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Показ сущности (presentation_manager.py): мастер показывает участникам сцены НПС, предмет или
// персонажа, открывает и закрывает им характеристики, снимает показ. Показ лежит в документе
// Redis полем presented_entity, открытые характеристики — строками player_seen.

const (
	seenNone = "none"
	seenFull = "full"
)

// presentedEntity — PresentedEntityView по порядку полей.
type presentedEntity struct {
	PresentationID uuid.UUID `json:"presentation_id"`
	SceneID        uuid.UUID `json:"scene_id"`
	EntityType     string    `json:"entity_type"`
	Entity         any       `json:"entity"`
	DataAccess     string    `json:"data_access"`
}

// publicInScene — _entity_is_public_in_scene: НПС и предметы из открытой части сцены, персонажи
// из её участников. Локацию показать нельзя.
func publicInScene(scene map[string]any, kind string, id uuid.UUID) bool {
	public := sceneElements(scene["public"])
	switch kind {
	case "npc":
		return slices.Contains(uidList(public["npc_ids"]), id)
	case "game_item":
		return slices.Contains(uidList(public["item_ids"]), id)
	case "player_character":
		return slices.Contains(uidList(scene["character_ids"]), id)
	}
	return false
}

func parsePresentAction(b *Body) (wsAction, bool) {
	role, kind, ok := actionBase(b)
	if !ok || role != "master" {
		return wsAction{}, false
	}
	var run func(ctx context.Context, s *Server, w *liveWorld) (bool, error)
	fields := []string{"presented_entity"}
	act := wsAction{role: "master", kind: kind, scenes: true}
	switch kind {
	case "present_entity", "grant_entity_data_access", "revoke_entity_data_access":
		scene, ok1 := reqUUID(b, "scene_id")
		id, ok2 := reqUUID(b, "entity_id")
		types := []string{"npc", "game_item", "player_character"}
		if kind == "present_entity" {
			types = append(types, "location")
		}
		b.Required("entity_type")
		entity := b.Literal("entity_type", types, false)
		access := seenNone
		if kind == "present_entity" && b.Has("data_access") {
			v := b.Enum("data_access", []string{seenNone, seenFull}, false)
			if v == nil {
				return wsAction{}, false
			}
			access = *v
		}
		if !ok1 || !ok2 || entity == nil || b.Err() != nil {
			return wsAction{}, false
		}
		if kind == "present_entity" {
			act.runtime = true
			run = func(ctx context.Context, s *Server, w *liveWorld) (bool, error) {
				return s.presentEntity(ctx, w, scene, *entity, id, access)
			}
		} else {
			access = seenFull
			if kind == "revoke_entity_data_access" {
				access = seenNone
			}
			fields = []string{"data_revealed_entities", "player_seen", "npcs", "items", "scenes"}
			run = func(ctx context.Context, s *Server, w *liveWorld) (bool, error) {
				return s.entityDataAccess(ctx, w, scene, *entity, id, access)
			}
		}
	case "dismiss_presented_entity":
		act.runtime, act.scenes = true, false
		run = func(ctx context.Context, s *Server, w *liveWorld) (bool, error) {
			return s.dismissPresented(ctx, w)
		}
	default:
		return wsAction{}, false
	}
	if b.Err() != nil {
		return wsAction{}, false
	}
	act.fields = fields
	act.run = func(ctx context.Context, s *Server, w *liveWorld, _ User) (bool, error) { return run(ctx, s, w) }
	return act, true
}

// presentEntity — present_entity: тело сущности как у мастера, характеристики — только с full.
func (s *Server) presentEntity(ctx context.Context, w *liveWorld, sceneID uuid.UUID, kind string, id uuid.UUID, access string) (bool, error) {
	scene := w.find("scene", sceneID)
	if scene == nil || !publicInScene(scene, kind, id) {
		return false, nil
	}
	p := &projector{s: s, w: w, user: w.master, master: true}
	found, err := p.found(ctx, objKey{kind, id})
	if errors.Is(err, missing) || err == nil && found == nil {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	raw, err := json.Marshal(found)
	if err != nil {
		return false, err
	}
	// Ключи — в порядке полей модели, как их пишет model_dump.
	bodyText := string(raw)
	body := parseOrdered(&bodyText)
	if body == nil {
		return false, nil
	}
	if body.get("data") != nil && access != seenFull {
		body = body.with("data", json.RawMessage("{}"))
	}
	entity, err := body.MarshalJSON()
	if err != nil {
		return false, err
	}
	text, err := json.Marshal(presentedEntity{PresentationID: uuid.New(), SceneID: sceneID, EntityType: kind,
		Entity: json.RawMessage(entity), DataAccess: access})
	if err != nil {
		return false, err
	}
	return true, s.Redis.Do(ctx, "JSON.SET", sessionKey(w.session, w.launched), ".presented_entity", string(text)).Err()
}

// dismissPresented — dismiss_presented_entity: снять показ; если показа нет — тоже успех.
func (s *Server) dismissPresented(ctx context.Context, w *liveWorld) (bool, error) {
	key := sessionKey(w.session, w.launched)
	text, err := s.Redis.Do(ctx, "JSON.GET", key, ".presented_entity").Text()
	if err != nil {
		return false, err
	}
	if isNull(json.RawMessage(text)) {
		return true, nil
	}
	return true, s.Redis.Do(ctx, "JSON.SET", key, ".presented_entity", "null").Err()
}

// entityDataAccess — grant/revoke_entity_data_access: всем игрокам стола открыть или закрыть
// характеристики сущности (строка player_seen по каноническому id) и попросить стол перечитать её.
func (s *Server) entityDataAccess(ctx context.Context, w *liveWorld, sceneID uuid.UUID, kind string, id uuid.UUID, access string) (bool, error) {
	scene := w.find("scene", sceneID)
	if scene == nil || !publicInScene(scene, kind, id) {
		return false, nil
	}
	return inTx(ctx, s, func(tx pgx.Tx) (bool, error) {
		seenKind, seenID, ok, err := s.seenEntry(ctx, tx, w, id)
		if err != nil || !ok || w.launched == nil {
			return false, err
		}
		players := []uuid.UUID{}
		for _, p := range w.players {
			if p.user != nil {
				players = append(players, *p.user)
			}
		}
		if len(players) == 0 {
			return true, nil
		}
		for _, u := range players {
			if _, err := tx.Exec(ctx, `INSERT INTO player_seen (id, launched_scenario_id, user_id, entity_type, entity_id,
					first_seen_at, data_access) VALUES ($1, $2, $3, $4, $5, now(), $6)
				ON CONFLICT ON CONSTRAINT uq_player_seen_entry DO UPDATE SET data_access = EXCLUDED.data_access`,
				uuid.New(), *w.launched, u, seenKind, seenID, access); err != nil {
				return false, err
			}
		}
		// journal_objects: тело перечитать — игрок видит теперь больше или меньше.
		_, err = tx.Exec(ctx, `INSERT INTO object_change (object_type, object_id, version, op, session_id, changed_at)
			VALUES ($1, $2, 0, 'updated', $3, now())`, kind, id, w.session)
		return err == nil, err
	})
}

// seenEntry — resolve_seen_entry_from_inner: вид сущности по её id (локации, НПС, предметы,
// персонажи) и id для player_seen — у копии НПС или предмета это её заготовка.
func (s *Server) seenEntry(ctx context.Context, tx pgx.Tx, w *liveWorld, id uuid.UUID) (string, uuid.UUID, bool, error) {
	var kind string
	switch {
	case w.has("location", id):
		return "location", id, true, nil
	case w.has("npc", id):
		kind = "npc"
	case w.has("game_item", id):
		kind = "game_item"
	case w.has("player_character", id):
		// У персонажа в мире стола copied_from нет (_convert_character его не кладёт): его id и есть канонический.
		return "player_character", id, true, nil
	default:
		return "", uuid.Nil, false, nil
	}
	var from *uuid.UUID
	if err := tx.QueryRow(ctx, `SELECT copied_from FROM `+kind+` WHERE id = $1`, id).Scan(&from); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return kind, id, true, nil
		}
		return "", uuid.Nil, false, err
	}
	if from != nil {
		return kind, *from, true, nil
	}
	return kind, id, true, nil
}
