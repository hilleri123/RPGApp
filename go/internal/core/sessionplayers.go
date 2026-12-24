package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/redis/go-redis/v9"
)

// Игроки за столом (player_manager.py): мастер меняет цвет игрока и снимает с него персонажа.
// Python пересобирает список игроков целиком, но тела остальных не меняет — Go правит одно поле.
// Выгнать игрока и выдать ему персонажа — sessionkick.go.

func parsePlayerAction(b *Body) (wsAction, bool) {
	role, kind, ok := actionBase(b)
	if !ok || role != "master" {
		return wsAction{}, false
	}
	m := sceneMsg{b}
	player, ok := m.id("player_id")
	if !ok {
		return wsAction{}, false
	}
	var act wsAction
	switch kind {
	case "master_set_player_color":
		color, okC := reqStr(b, "color")
		if !okC {
			return wsAction{}, false
		}
		act = wsAction{role: "master", kind: kind, fields: []string{"players", "self_player"}, ready: playersReady,
			run: func(ctx context.Context, s *Server, w *liveWorld, _ User) (bool, error) {
				return s.setPlayerColor(ctx, w, player, color)
			}}
	case "master_deselect_character":
		extra := &[]string{}
		act = wsAction{role: "master", kind: kind, fields: []string{"players", "scenes", "self_player"}, scenes: true,
			extra: extra, ready: playersReady,
			run: func(ctx context.Context, s *Server, w *liveWorld, _ User) (bool, error) {
				return s.deselectCharacter(ctx, w, player, extra)
			}}
	case "kick_player":
		var gone []uuid.UUID
		session := ""
		act = wsAction{role: "master", kind: kind, fields: []string{"players"}, ready: playersReady,
			run: func(ctx context.Context, s *Server, w *liveWorld, _ User) (bool, error) {
				session = w.session.String()
				return s.kickSessionPlayer(ctx, w, player, &gone)
			},
			after: func(s *Server) {
				for _, u := range gone {
					s.sessions.drop(session, u, forbiddenMessage(session, "kicked"))
				}
			}}
	case "master_assign_character":
		character, okC := m.id("character_id")
		if !okC {
			return wsAction{}, false
		}
		extra := &[]string{}
		act = wsAction{role: "master", kind: kind, fields: []string{"players", "characters", "scenes", "self_player"},
			scenes: true, extra: extra, ready: playersReady,
			run: func(ctx context.Context, s *Server, w *liveWorld, _ User) (bool, error) {
				return s.assignSessionCharacter(ctx, w, player, character, extra)
			}}
	default:
		return wsAction{}, false
	}
	if b.Err() != nil {
		return wsAction{}, false
	}
	return act, true
}

// Поля моделей PlayerWithCharacter, User и PlayerCharacter по порядку: так их пишет model_dump.
var (
	playerFields = []string{"game_session_id", "character_id", "name", "id", "application_id", "joined_at", "user",
		"is_ready", "is_active", "color", "icon_url", "img_url", "character"}
	playerUserFields = []string{"email", "full_name", "id", "is_admin", "can_be_master", "is_active", "telegram_id",
		"icon_url", "img_url"}
	playerCharacterFields = []string{"name", "short_desc", "story", "icon_url", "img_url", "tags", "location_id",
		"bound_user_id", "card_version", "id", "application_id", "source_entity_id", "copied_from", "data",
		"owned_items", "containers"}
)

// playersCanonical — список игроков уже в виде model_dump. Python пересобирает его целиком и
// выбрасывает лишнее (снимок после выдачи персонажа): такой список Go не правит по одному полю.
func playersCanonical(ctx context.Context, s *Server, w *liveWorld) bool {
	text, err := s.Redis.Do(ctx, "JSON.GET", sessionKey(w.session, w.launched), ".players").Text()
	if err != nil {
		return false
	}
	var list []json.RawMessage
	if json.Unmarshal([]byte(text), &list) != nil {
		return false
	}
	keys := func(raw json.RawMessage, want []string, nullable bool) (ordered, bool) {
		if nullable && isNull(raw) {
			return nil, true
		}
		body := string(raw)
		o := parseOrdered(&body)
		if o == nil || len(o) != len(want) {
			return nil, false
		}
		for i, p := range o {
			if p.key != want[i] {
				return nil, false
			}
		}
		return o, true
	}
	for _, raw := range list {
		p, ok := keys(raw, playerFields, false)
		if !ok {
			return false
		}
		if _, ok := keys(p.get("user"), playerUserFields, false); !ok {
			return false
		}
		if _, ok := keys(p.get("character"), playerCharacterFields, true); !ok {
			return false
		}
	}
	return true
}

// docPlayer — индекс игрока в списке документа и его character_id. -1 — игрока нет.
func (s *Server) docPlayer(ctx context.Context, w *liveWorld, player uuid.UUID) (int, *uuid.UUID, error) {
	text, err := s.Redis.Do(ctx, "JSON.GET", sessionKey(w.session, w.launched), ".players").Text()
	if errors.Is(err, redis.Nil) {
		return -1, nil, nil
	}
	if err != nil {
		return -1, nil, err
	}
	var players []struct {
		ID          any `json:"id"`
		CharacterID any `json:"character_id"`
	}
	if err := json.Unmarshal([]byte(text), &players); err != nil {
		return -1, nil, err
	}
	for i, p := range players {
		if id := uidOf(p.ID); id != nil && *id == player {
			return i, uidOf(p.CharacterID), nil
		}
	}
	return -1, nil, nil
}

func (s *Server) setPlayerColor(ctx context.Context, w *liveWorld, player uuid.UUID, color string) (bool, error) {
	i, _, err := s.docPlayer(ctx, w, player)
	if err != nil || i < 0 {
		return false, err
	}
	tag, err := s.DB.Exec(ctx, `UPDATE player SET color = $2 WHERE id = $1`, player, color)
	if err != nil || tag.RowsAffected() == 0 {
		return false, err
	}
	if err := s.canonPlayers(ctx, w); err != nil {
		return false, err
	}
	value, _ := json.Marshal(color)
	return true, s.Redis.Do(ctx, "JSON.SET", sessionKey(w.session, w.launched), fmt.Sprintf(".players[%d].color", i),
		string(value)).Err()
}

func (s *Server) deselectCharacter(ctx context.Context, w *liveWorld, player uuid.UUID, extra *[]string) (bool, error) {
	i, old, err := s.docPlayer(ctx, w, player)
	if err != nil || i < 0 {
		return false, err
	}
	if old == nil {
		return true, nil // персонажа и не было: «да», полей нет
	}
	// _remove_character_from_scenes: сцены пишутся, только если персонаж где-то стоял; ходы не пересчитываются.
	if _, err := s.runScenes(ctx, w, func(ctx context.Context, sw *sceneWork) (bool, error) {
		changed := false
		for _, sc := range sw.scenes {
			if sc.removeCharacter(*old) {
				changed = true
			}
		}
		return changed, nil
	}, extra); err != nil {
		return false, err
	}
	// Колонка JSON без none_as_null: None у SQLAlchemy — JSON null, а не NULL.
	if _, err := s.DB.Exec(ctx, `UPDATE player SET character_id = NULL, character_snapshot = 'null'::json,
			character_source_type = NULL WHERE id = $1`, player); err != nil {
		return false, err
	}
	if err := s.canonPlayers(ctx, w); err != nil {
		return false, err
	}
	key, at := sessionKey(w.session, w.launched), fmt.Sprintf(".players[%d]", i)
	for _, field := range []string{"character_id", "character", "character_snapshot"} {
		if err := s.Redis.Do(ctx, "JSON.SET", key, at+"."+field, "null").Err(); err != nil {
			return false, err
		}
	}
	// d.pop("character_source_type"): ключа нет, а не null. В списке вида модели его и так нет.
	if err := s.Redis.Do(ctx, "JSON.DEL", key, at+".character_source_type").Err(); err != nil {
		return false, err
	}
	// journal_objects: тело персонажа перечитать — игрок видит его теперь как чужого.
	_, err = inTx(ctx, s, func(tx pgx.Tx) (bool, error) {
		_, err := tx.Exec(ctx, `INSERT INTO object_change (object_type, object_id, version, op, session_id, changed_at)
			VALUES ('player_character', $1, 0, 'updated', $2, now())`, *old, w.session)
		return err == nil, err
	})
	return true, err
}

// playerExtras — ключи, которые Python дописывает игроку мимо модели (снять и выдать персонажа):
// при следующем чтении PlayerWithCharacter их отбрасывает.
var playerExtras = map[string]bool{"character_snapshot": true, "character_source_type": true}

// canonicalPlayers — список игроков так, как его запишет Python после model_validate и model_dump.
// false — Go не уверен, что пересоберёт его так же: значение, которое модель меняет, а не отбрасывает.
func canonicalPlayers(text string) ([]byte, bool) {
	var list []json.RawMessage
	if json.Unmarshal([]byte(text), &list) != nil {
		return nil, false
	}
	out := make([]seatedPlayer, 0, len(list))
	for _, raw := range list {
		var plain map[string]any
		if json.Unmarshal(raw, &plain) != nil || plain == nil {
			return nil, false
		}
		p, err := normPlayer(raw)
		if err != nil {
			return nil, false
		}
		seat := seatedPlayer{lobbyPlayer: p}
		// Сырые байты персонажа: json.Marshal из map переставил бы ключи контейнеров по алфавиту.
		var rawFields map[string]json.RawMessage
		_ = json.Unmarshal(raw, &rawFields)
		if ch, ok := plain["character"]; ok && ch != nil {
			c, err := normCharacter(rawFields["character"])
			if err != nil {
				return nil, false
			}
			seat.Character = &c
			// Персонаж — снимок со своими полями: те, что есть и в модели, должны дойти как были.
			var back map[string]any
			cRaw, _ := json.Marshal(c)
			_ = json.Unmarshal(cRaw, &back)
			for k, v := range asMap(ch) {
				if bv, in := back[k]; in && !sameJSON(v, bv) {
					return nil, false
				}
			}
		}
		var back map[string]any
		pRaw, _ := json.Marshal(seat)
		_ = json.Unmarshal(pRaw, &back)
		for k, v := range plain {
			if k == "character" {
				continue
			}
			bv, in := back[k]
			if !in && !playerExtras[k] || in && !sameJSON(v, bv) {
				return nil, false
			}
		}
		out = append(out, seat)
	}
	raw, err := json.Marshal(out)
	return raw, err == nil
}

// playersReady — список игроков в виде модели или Go пересоберёт его так же, как Python.
func playersReady(ctx context.Context, s *Server, w *liveWorld) bool {
	if playersCanonical(ctx, s, w) {
		return true
	}
	text, err := s.Redis.Do(ctx, "JSON.GET", sessionKey(w.session, w.launched), ".players").Text()
	if err != nil {
		return false
	}
	_, ok := canonicalPlayers(text)
	return ok
}

// canonPlayers — в очереди стола, перед первой записью игроков: переписать список видом модели,
// как это делает Python, читая и записывая его целиком. Действие без записи списка не трогает.
func (s *Server) canonPlayers(ctx context.Context, w *liveWorld) error {
	if playersCanonical(ctx, s, w) {
		return nil
	}
	key := sessionKey(w.session, w.launched)
	text, err := s.Redis.Do(ctx, "JSON.GET", key, ".players").Text()
	if err != nil {
		return err
	}
	raw, ok := canonicalPlayers(text)
	if !ok {
		return errHandOff
	}
	if err := s.Redis.Do(ctx, "JSON.SET", key, ".players", string(raw)).Err(); err != nil {
		return err
	}
	if !playersCanonical(ctx, s, w) {
		return fmt.Errorf("список игроков не стал видом модели")
	}
	return nil
}
