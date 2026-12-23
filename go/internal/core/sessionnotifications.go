package core

import (
	"context"
	"encoding/json"
	"errors"
	"slices"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

// Уведомления стола (notification_manager.read_notifications): мастер или игрок отмечает свои
// уведомления прочитанными. Они лежат в документе Redis, тела Go не пересобирает — только readed_by.

func parseNotificationAction(b *Body) (wsAction, bool) {
	role, kind, ok := actionBase(b)
	if !ok || kind != "read_notifications" || role != "master" && role != "player" {
		return wsAction{}, false
	}
	if b.Raw("notifications_ids") == nil {
		return wsAction{}, false // поле обязательно, null не список
	}
	ids := b.UUIDs("notifications_ids")
	if b.Err() != nil {
		return wsAction{}, false
	}
	return wsAction{role: role, kind: kind, fields: []string{"notifications"},
		run: func(ctx context.Context, s *Server, w *liveWorld, u User) (bool, error) {
			return s.readNotifications(ctx, w, u.ID, ids)
		}}, true
}

func (s *Server) readNotifications(ctx context.Context, w *liveWorld, user uuid.UUID, ids []uuid.UUID) (bool, error) {
	key := sessionKey(w.session, w.launched)
	text, err := s.Redis.Do(ctx, "JSON.GET", key, ".notifications").Text()
	if errors.Is(err, redis.Nil) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var list []json.RawMessage
	if err := json.Unmarshal([]byte(text), &list); err != nil {
		return false, err
	}
	uuids := func(raw json.RawMessage) ([]uuid.UUID, bool) {
		var items []string
		if raw == nil || isNull(raw) {
			return nil, true
		}
		if json.Unmarshal(raw, &items) != nil {
			return nil, false
		}
		out := make([]uuid.UUID, 0, len(items))
		for _, it := range items {
			id, ok := pyUUID(it)
			if !ok {
				return nil, false
			}
			out = append(out, id)
		}
		return out, true
	}
	updated := false
	for i, raw := range list {
		body := string(raw)
		n := parseOrdered(&body)
		if n == nil {
			return false, errors.New("уведомление не объект")
		}
		var idText string
		_ = json.Unmarshal(n.get("id"), &idText)
		id, _ := pyUUID(idText)
		if !slices.Contains(ids, id) {
			continue
		}
		recipients, ok1 := uuids(n.get("recipients"))
		readers, ok2 := uuids(n.get("readed_by"))
		if !ok1 || !ok2 {
			return false, errors.New("уведомление с кривыми получателями")
		}
		if !slices.Contains(recipients, user) || slices.Contains(readers, user) {
			continue
		}
		// Тело как у model_dump: readed_by — строки uuid, уже прочитавшие остаются как были.
		var readersRaw []json.RawMessage
		if r := n.get("readed_by"); r != nil && !isNull(r) {
			_ = json.Unmarshal(r, &readersRaw)
		}
		me, _ := json.Marshal(user.String())
		next, err := json.Marshal(append(readersRaw, me))
		if err != nil {
			return false, err
		}
		n = n.with("readed_by", next)
		out, err := n.MarshalJSON()
		if err != nil {
			return false, err
		}
		list[i] = out
		updated = true
	}
	if !updated {
		return false, nil
	}
	out, err := json.Marshal(list)
	if err != nil {
		return false, err
	}
	return true, s.Redis.Do(ctx, "JSON.SET", key, ".notifications", string(out)).Err()
}
