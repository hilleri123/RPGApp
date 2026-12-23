package core

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Сцены идущей игры (managers/session/scene_manager.py). Сцена — строка session_scene, её
// версию двигает триггер базы, и до клиентов она доходит журналом.

// parseSceneFlag — SetMergeSubscenes и SetShowParentSceneMap: флаг одной сцены.
func parseSceneFlag(b *Body) (wsAction, bool) {
	role, kind, ok := actionBase(b)
	if !ok || role != "master" || kind != "set_merge_subscenes" && kind != "set_show_parent_scene_map" {
		return wsAction{}, false
	}
	scene, ok := reqUUID(b, "scene_id")
	if !ok {
		return wsAction{}, false
	}
	value := b.LaxBool("value")
	if value == nil || b.Err() != nil {
		return wsAction{}, false
	}
	key, want := "merge_subscenes", *value
	if kind == "set_show_parent_scene_map" {
		key = "show_parent_scene_map"
	}
	return wsAction{role: role, kind: kind, fields: []string{"scenes"}, scenes: true,
		run: func(ctx context.Context, s *Server, w *liveWorld, _ User) (bool, error) {
			body := w.scene(scene)
			if body == nil {
				return false, nil
			}
			// Карта родителя есть только у подсцены.
			if key == "show_parent_scene_map" && body["parent_scene_id"] == nil {
				return false, nil
			}
			if truthy(body[key]) == want {
				return false, nil
			}
			return s.patchScene(ctx, w.session, scene, key, want)
		}}, true
}

// scene — сцена мира по id (inner.scenes, тела уже нормализованы).
func (w *liveWorld) scene(id uuid.UUID) map[string]any {
	for _, sc := range w.scenes {
		if got, ok := pyUUID(sc["id"]); ok && got == id {
			return sc
		}
	}
	return nil
}

// patchScene меняет поле одной сцены, не трогая остальное тело.
func (s *Server) patchScene(ctx context.Context, session, scene uuid.UUID, key string, value any) (bool, error) {
	return inTx(ctx, s, func(tx pgx.Tx) (bool, error) {
		var raw *string
		err := tx.QueryRow(ctx, `SELECT body::text FROM session_scene WHERE id = $1 AND session_id = $2 FOR UPDATE`,
			scene, session).Scan(&raw)
		if errors.Is(err, pgx.ErrNoRows) {
			return false, errNoSceneRow
		}
		if err != nil {
			return false, err
		}
		v, err := json.Marshal(value)
		if err != nil {
			return false, err
		}
		text, err := json.Marshal(parseOrdered(raw).with(key, v))
		if err != nil {
			return false, err
		}
		_, err = tx.Exec(ctx, `UPDATE session_scene SET body = $3::text::json WHERE id = $1 AND session_id = $2`,
			scene, session, string(text))
		return err == nil, err
	})
}

var errNoSceneRow = errors.New("сцены нет в session_scene")
