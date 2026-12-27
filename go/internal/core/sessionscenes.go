package core

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Сцены идущей игры (managers/session/scene_manager.py). Сцена — строка session_scene, её
// версию двигает триггер базы, и до клиентов она доходит журналом. Каждое действие читает
// все сцены, меняет их и пишет назад только изменённые строки, как SessionObjectStore.save.

// sceneWork — то, что действие делает со сценами стола внутри одной транзакции.
type sceneWork struct {
	s      *Server
	w      *liveWorld
	tx     pgx.Tx
	scenes []*sceneInner
	rules  *projector

	seen     []uuid.UUID // новые «видел» для игроков (_save_seen)
	extra    []string    // поля сверх обычных: map_overlays
	overlays func(list []ordered) ([]ordered, bool)
	actions  func(list []ordered) ([]ordered, bool)
	npcJoin  *[2]uuid.UUID // сцена и НПС для строки хроники «в сцене»
	// goneScenes — сцены, удалённые за эту работу: их ходы уходят вместе с ними.
	goneScenes map[uuid.UUID]bool
}

func (sw *sceneWork) find(id uuid.UUID) *sceneInner {
	for _, sc := range sw.scenes {
		if sc.ID == id {
			return sc
		}
	}
	return nil
}

// recompute — _recompute_available_actions_for_scene: кнопки ходов сцены от правил.
func (sw *sceneWork) recompute(ctx context.Context, sc *sceneInner) error {
	raw, err := json.Marshal(sc)
	if err != nil {
		return err
	}
	var body map[string]any
	if err := decodeNumbers(raw, &body); err != nil {
		return err
	}
	offered, err := sw.rules.sceneActions(ctx, body)
	if err != nil {
		return err
	}
	sc.AvailableActionsByRole, err = json.Marshal(offered)
	return err
}

// sceneAction — действие над сценами: run меняет сцены и говорит, было ли что менять.
func sceneAction(kind string, fields []string, run func(ctx context.Context, sw *sceneWork) (bool, error)) wsAction {
	extra := &[]string{}
	return wsAction{role: "master", kind: kind, fields: fields, scenes: true, extra: extra,
		run: func(ctx context.Context, s *Server, w *liveWorld, _ User) (bool, error) {
			return s.runScenes(ctx, w, run, extra)
		}}
}

func (s *Server) runScenes(ctx context.Context, w *liveWorld, run func(ctx context.Context, sw *sceneWork) (bool, error),
	extra *[]string) (bool, error) {
	var join *[2]uuid.UUID
	ok, err := inTx(ctx, s, func(tx pgx.Tx) (bool, error) {
		scenes, err := s.sceneRows(ctx, tx, w.session)
		if err != nil {
			return false, err
		}
		sw := &sceneWork{s: s, w: w, tx: tx, scenes: scenes,
			rules: &projector{s: s, w: w, user: w.master, master: true}}
		changed, err := run(ctx, sw)
		if err != nil || !changed {
			return false, err
		}
		if err := saveScenes(ctx, tx, w.session, sw.scenes); err != nil {
			return false, err
		}
		if sw.actions != nil {
			if err := s.saveActions(ctx, tx, w.session, sw.actions); err != nil {
				return false, err
			}
		}
		if sw.overlays != nil {
			list, err := loadRows(ctx, tx, "session_map_overlay", w.session)
			if err != nil {
				return false, err
			}
			if after, changed := sw.overlays(list); changed {
				for i, o := range after {
					after[i] = overlayRecord(o)
				}
				if err := saveList(ctx, tx, "session_map_overlay", "map_overlay", w.session, after); err != nil {
					return false, err
				}
				sw.extra = append(sw.extra, "map_overlays")
			}
		}
		*extra = sw.extra
		if err := s.addSeen(ctx, tx, w, sw.seen); err != nil {
			return false, err
		}
		join = sw.npcJoin
		return true, nil
	})
	if err != nil || !ok {
		return false, err
	}
	// Документ в Redis больше не держит сцен (set_field): иначе пустой список в базе
	// снова заполнился бы из него.
	_ = s.Redis.Do(ctx, "JSON.SET", sessionKey(w.session, w.launched), ".scenes", "[]").Err()
	if join != nil {
		if err := s.chronicleSceneJoin(ctx, w.scenario, join[0], join[1]); err != nil {
			s.Log.Error("хроника: НПС в сцене", "scene", join[0], "npc", join[1], "err", err)
		}
	}
	return true, nil
}

// loadRows — тела строк стола по порядку (SessionObjectStore.load), без _position.
// Порядок ключей сохраняется: Python пишет их порядком модели, вложенное — как прислали.
func loadRows(ctx context.Context, tx pgx.Tx, table string, session uuid.UUID) ([]ordered, error) {
	if !sessionTables[table] {
		return nil, fmt.Errorf("не таблица стола: %s", table)
	}
	rows, err := tx.Query(ctx, `SELECT body::text FROM `+table+` WHERE session_id = $1
		ORDER BY coalesce((body->>'_position')::int, 0), ctid`, session)
	if err != nil {
		return nil, err
	}
	texts, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	out := make([]ordered, 0, len(texts))
	for _, t := range texts {
		body := parseOrdered(&t)
		if body == nil {
			return nil, fmt.Errorf("строка %s не объект JSON", table)
		}
		out = append(out, body.without("_position"))
	}
	return out, nil
}

// saveList — set_field для ходов и рисунков: список целиком, позиции заново.
func saveList(ctx context.Context, tx pgx.Tx, table, objectType string, session uuid.UUID, list []ordered) error {
	bodies := make([]ordered, len(list))
	for i, body := range list {
		bodies[i] = body.set("_position", i)
	}
	return saveRows(ctx, tx, table, objectType, session, bodies)
}

// saveActions — set_field("actions"): edit меняет список ходов.
func (s *Server) saveActions(ctx context.Context, tx pgx.Tx, session uuid.UUID,
	edit func([]ordered) ([]ordered, bool)) error {
	list, err := loadRows(ctx, tx, "session_action", session)
	if err != nil {
		return err
	}
	// Python пишет ходы дампом ActionRecord: тела без умолчаний он бы переписал.
	for i, a := range list {
		list[i] = actionRecord(a)
	}
	after, _ := edit(list)
	return saveList(ctx, tx, "session_action", "action", session, after)
}

// actionRecord — ActionRecord.model_dump: поля по порядку модели, пропущенные — умолчаниями.
func actionRecord(o ordered) ordered {
	val := func(key, def string) json.RawMessage {
		if v := o.get(key); v != nil {
			return v
		}
		return json.RawMessage(def)
	}
	shaped := func(key string, open byte, def string) json.RawMessage {
		v := bytes.TrimSpace(o.get(key))
		if len(v) == 0 || v[0] != open {
			return json.RawMessage(def)
		}
		return v
	}
	return ordered{
		{"id", val("id", "null")}, {"actionKey", val("actionKey", "null")}, {"can_close", val("can_close", "false")},
		{"status", val("status", `"active"`)}, {"tags", val("tags", "null")}, {"scene_id", val("scene_id", "null")},
		{"participants", shaped("participants", '{',
			`{"gmUserId":null,"initiatorUserId":null,"participants":[],"placeholders":{}}`)},
		{"participantIds", shaped("participantIds", '[', "[]")}, {"workflow", shaped("workflow", '{', "{}")},
		{"issues", shaped("issues", '[', "[]")}, {"lastError", val("lastError", "null")},
		{"sessionPatch", val("sessionPatch", "null")},
	}
}

// overlayRecord — MapOverlay.model_dump: id, location_id, canvas_id, name, scene.
func overlayRecord(o ordered) ordered {
	val := func(key, def string) json.RawMessage {
		if v := o.get(key); v != nil {
			return v
		}
		return json.RawMessage(def)
	}
	return ordered{{"id", val("id", "null")}, {"location_id", val("location_id", "null")},
		{"canvas_id", val("canvas_id", "null")}, {"name", val("name", `""`)}, {"scene", val("scene", "{}")}}
}

// rowID — uuid поля строки стола, как UUID(str(value)).
func (o ordered) rowID(key string) (uuid.UUID, bool) {
	var v any
	if decodeNumbers(o.get(key), &v) != nil {
		return uuid.Nil, false
	}
	return pyUUID(v)
}

// addSeen — persist_seen_delta для запущенного сценария: каждый игрок стола «видел» эти объекты.
func (s *Server) addSeen(ctx context.Context, tx pgx.Tx, w *liveWorld, ids []uuid.UUID) error {
	if len(ids) == 0 || w.launched == nil {
		return nil
	}
	copied := map[uuid.UUID]*uuid.UUID{}
	// Персонаж в мире стола без copied_from (_convert_character его не кладёт): Python пишет его собственный id.
	for _, table := range []string{"npc", "game_item"} {
		rows, err := tx.Query(ctx, `SELECT id, copied_from FROM `+table+` WHERE id = ANY($1)`, ids)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id uuid.UUID
			var from *uuid.UUID
			if err := rows.Scan(&id, &from); err != nil {
				rows.Close()
				return err
			}
			copied[id] = from
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
	}
	type entry struct {
		kind string
		id   uuid.UUID
	}
	var entries []entry
	known := map[entry]bool{}
	for _, id := range ids {
		e := entry{"unknown", id}
		switch {
		case w.has("location", id):
			e = entry{"location", id}
		case w.has("npc", id):
			e = entry{"npc", id}
		case w.has("game_item", id):
			e = entry{"game_item", id}
		case w.has("player_character", id):
			e = entry{"player_character", id}
		}
		if e.kind != "location" && e.kind != "unknown" && copied[id] != nil {
			e.id = *copied[id]
		}
		if !known[e] {
			known[e] = true
			entries = append(entries, e)
		}
	}
	for _, p := range w.players {
		if p.user == nil {
			continue
		}
		for _, e := range entries {
			if _, err := tx.Exec(ctx, `INSERT INTO player_seen (id, launched_scenario_id, user_id, entity_type, entity_id,
					first_seen_at, data_access) VALUES ($1, $2, $3, $4, $5, now(), 'none')
				ON CONFLICT ON CONSTRAINT uq_player_seen_entry DO NOTHING`,
				uuid.New(), *w.launched, *p.user, e.kind, e.id); err != nil {
				return err
			}
		}
	}
	return nil
}

// chronicleSceneJoin — _chronicle_npc(joined=True): «НПС в сцене» со штампом игры.
func (s *Server) chronicleSceneJoin(ctx context.Context, scenario, scene, npc uuid.UUID) error {
	stamp, err := s.stampFor(ctx, scenario, &scene)
	if err != nil {
		return err
	}
	text, err := renderChronicle(chronicleSceneJoin, "", &npc, nil, stamp)
	if err != nil {
		return err
	}
	kind := "npc"
	_, err = s.DB.Exec(ctx, `INSERT INTO chronicle_line (id, scenario_id, kind, text, subject_kind, subject_id, real_at,
			game_time, scene_id, scene_time, location_id, payload, author_user_id)
		VALUES ($1, $2, $3, $4, $5, $6, now(), $7, $8, $9, $10, '{}', NULL)`,
		uuid.New(), scenario, chronicleSceneJoin, text, &kind, npc, stamp.gameTime, stamp.sceneID, stamp.sceneTime, stamp.locationID)
	return err
}

// hasZone — время с поясом. Мастер двигает часы без пояса, а начало сценария хранится с ним.
var hasZone = regexp.MustCompile(`(Z|[+-]\d\d:\d\d)$`)

// sessionGameTime — session_game_time_str: время игры, а без него — начало сценария. Пояс, если
// он был, остаётся (у Python терялся): без него браузер принимал время UTC за местное, и новая
// сцена отставала от игры на три часа.
func (s *Server) sessionGameTime(ctx context.Context, w *liveWorld) (*string, error) {
	if w.currentTime != nil {
		if t, ok := pyDatetime(*w.currentTime); ok {
			text := t.Format("2006-01-02T15:04:05")
			if hasZone.MatchString(*w.currentTime) {
				text += "Z"
			}
			return &text, nil
		}
	}
	var starts *time.Time
	if err := s.DB.QueryRow(ctx, `SELECT scenario_starts_at FROM scenario WHERE id = $1`, w.scenario).Scan(&starts); err != nil {
		return nil, err
	}
	if starts == nil {
		return nil, nil
	}
	text := starts.UTC().Format("2006-01-02T15:04:05") + "Z"
	return &text, nil
}

// newSceneData — _new_scene_data: начальные данные сцены от правил; молчат — {}.
func (s *Server) newSceneData(ctx context.Context, rule string) json.RawMessage {
	var raw json.RawMessage
	ask := map[string]any{"system": rule, "kind": "init", "entity": "scene"}
	if err := s.Rules.Remembered(ctx, "/card", ask, &raw); err != nil || len(raw) == 0 || isNull(raw) {
		return json.RawMessage("{}")
	}
	return raw
}

// ── разбор сообщений ────────────────────────────────────────────────────────

type sceneMsg struct {
	b *Body
}

func (m sceneMsg) id(name string) (uuid.UUID, bool) { return reqUUID(m.b, name) }

// optID — Optional[UUID]: нет или null — nil; кривое — ошибка разбора.
func (m sceneMsg) optID(name string) (*uuid.UUID, bool) {
	raw := m.b.Raw(name)
	if raw == nil || isNull(raw) {
		return nil, true
	}
	id := m.b.UUID(name)
	return id, id != nil
}

func parseSceneAction(b *Body) (wsAction, bool) {
	role, kind, ok := actionBase(b)
	if !ok || role != "master" {
		return wsAction{}, false
	}
	m := sceneMsg{b}
	var act wsAction
	switch kind {
	case "set_merge_subscenes", "set_show_parent_scene_map":
		act, ok = parseSceneFlag(m, kind)
	case "move_to_scene":
		act, ok = parseMoveToScene(m)
	case "move_out_scene":
		act, ok = parseMoveOutScene(m)
	case "clear_scene_side":
		act, ok = parseClearSceneSide(m)
	case "make_element_public":
		act, ok = parseMakePublic(m)
	case "move_character_to_scene":
		act, ok = parseMoveCharacter(m)
	case "update_scene_data":
		act, ok = parseSceneData(m)
	case "set_scene_time":
		act, ok = parseSceneTime(m)
	case "add_scene":
		act, ok = parseAddScene(m)
	case "set_scene_location":
		act, ok = parseSceneLocation(m)
	case "del_scene":
		act, ok = parseDelScene(m)
	case "scene_expand":
		act, ok = parseExpandScene(m)
	case "scene_collapse":
		act, ok = parseCollapseScene(m)
	default:
		return wsAction{}, false
	}
	if !ok || b.Err() != nil {
		return wsAction{}, false
	}
	return act, true
}

// parseSceneFlag — SetMergeSubscenes и SetShowParentSceneMap.
func parseSceneFlag(m sceneMsg, kind string) (wsAction, bool) {
	scene, ok := m.id("scene_id")
	value := m.b.LaxBool("value")
	if !ok || value == nil {
		return wsAction{}, false
	}
	want := *value
	return sceneAction(kind, []string{"scenes"}, func(_ context.Context, sw *sceneWork) (bool, error) {
		sc := sw.find(scene)
		if sc == nil {
			return false, nil
		}
		if kind == "set_show_parent_scene_map" {
			// Карта родителя есть только у подсцены.
			if sc.ParentSceneID == nil || sc.ShowParentSceneMap == want {
				return false, nil
			}
			sc.ShowParentSceneMap = want
			return true, nil
		}
		if sc.MergeSubscenes == want {
			return false, nil
		}
		sc.MergeSubscenes = want
		return true, nil
	}), true
}

func parseMoveToScene(m sceneMsg) (wsAction, bool) {
	scene, ok := m.id("scene_id")
	npc, okN := m.optID("npc_id")
	item, okI := m.optID("item_id")
	if !ok || !okN || !okI {
		return wsAction{}, false
	}
	return sceneAction("move_to_scene", []string{"scenes"}, func(ctx context.Context, sw *sceneWork) (bool, error) {
		sc := sw.find(scene)
		if sc == nil {
			return false, nil
		}
		target := sc.Private
		updated, npcAdded := false, false
		if npc != nil && !slices.Contains(target.NpcIDs, *npc) {
			target.NpcIDs = append(target.NpcIDs, *npc)
			updated, npcAdded = true, true
		}
		if item != nil && !slices.Contains(target.ItemIDs, *item) {
			target.ItemIDs = append(target.ItemIDs, *item)
			updated = true
		}
		if !updated {
			return false, nil
		}
		if err := sw.recompute(ctx, sc); err != nil {
			return false, err
		}
		if npcAdded {
			sw.npcJoin = &[2]uuid.UUID{scene, *npc}
		}
		return true, nil
	}), true
}

func parseMoveOutScene(m sceneMsg) (wsAction, bool) {
	scene, ok := m.id("scene_id")
	npc, okN := m.optID("npc_id")
	item, okI := m.optID("item_id")
	obstacle, okO := m.optID("obstacle_id")
	if !ok || !okN || !okI || !okO {
		return wsAction{}, false
	}
	return sceneAction("move_out_scene", []string{"scenes"}, func(ctx context.Context, sw *sceneWork) (bool, error) {
		sc := sw.find(scene)
		if sc == nil {
			return false, nil
		}
		updated := false
		for _, part := range []*sceneSide{sc.Public, sc.Private} {
			if npc != nil && len(part.NpcIDs) > 0 {
				kept := withoutID(part.NpcIDs, *npc)
				updated = updated || len(kept) != len(part.NpcIDs)
				part.NpcIDs = kept
			}
			if item != nil && len(part.ItemIDs) > 0 {
				kept := withoutID(part.ItemIDs, *item)
				updated = updated || len(kept) != len(part.ItemIDs)
				part.ItemIDs = kept
			}
			if obstacle != nil && len(part.Obstacles) > 0 {
				kept := []json.RawMessage{}
				for _, ob := range part.Obstacles {
					if id := obstacleID(ob); id == nil || *id != *obstacle {
						kept = append(kept, ob)
					}
				}
				updated = updated || len(kept) != len(part.Obstacles)
				part.Obstacles = kept
			}
		}
		if !updated {
			return false, nil
		}
		return true, sw.recompute(ctx, sc)
	}), true
}

func parseClearSceneSide(m sceneMsg) (wsAction, bool) {
	scene, ok := m.id("scene_id")
	side := m.b.Literal("side", []string{"public", "private"}, false)
	if !ok || side == nil || !m.b.Has("side") {
		return wsAction{}, false
	}
	which := *side
	return sceneAction("clear_scene_side", []string{"scenes"}, func(ctx context.Context, sw *sceneWork) (bool, error) {
		sc := sw.find(scene)
		if sc == nil {
			return false, nil
		}
		sc.syncProjection()
		pick := func(pub, priv *sceneSide) *sceneSide {
			if which == "public" {
				return pub
			}
			return priv
		}
		var parts []*sceneSide
		for _, b := range sc.Containers {
			parts = append(parts, pick(b.Public, b.Private))
		}
		parts = append(parts, pick(sc.Public, sc.Private))
		updated := false
		for _, part := range parts {
			if part == nil {
				continue
			}
			if len(part.NpcIDs) > 0 || len(part.ItemIDs) > 0 || len(part.ObstacleIDs) > 0 || len(part.Obstacles) > 0 {
				updated = true
			}
			part.NpcIDs, part.ItemIDs, part.ObstacleIDs, part.Obstacles = []uuid.UUID{}, []uuid.UUID{}, []uuid.UUID{}, []json.RawMessage{}
		}
		if !updated {
			return false, nil
		}
		// Фишки снятых объектов на холстах тоже убираем, персонажи остаются.
		remaining := map[uuid.UUID]bool{}
		for _, b := range sc.Containers {
			for _, part := range []*sceneSide{b.Public, b.Private} {
				for _, list := range [][]uuid.UUID{part.NpcIDs, part.ItemIDs, part.ObstacleIDs} {
					for _, id := range list {
						remaining[id] = true
					}
				}
			}
		}
		for _, cv := range sc.Canvases {
			kept := []sceneToken{}
			for _, t := range cv.Tokens {
				if t.EntityType == "character" || remaining[t.EntityID] {
					kept = append(kept, t)
				}
			}
			cv.Tokens = kept
		}
		return true, sw.recompute(ctx, sc)
	}), true
}

func parseMakePublic(m sceneMsg) (wsAction, bool) {
	scene, ok := m.id("scene_id")
	npc, okN := m.optID("npc_id")
	item, okI := m.optID("item_id")
	obstacle, okO := m.optID("obstacle_id")
	public := m.b.LaxBool("public")
	if !ok || !okN || !okI || !okO || public == nil {
		return wsAction{}, false
	}
	toPublic := *public
	return sceneAction("make_element_public", []string{"scenes", "npcs", "items"}, func(ctx context.Context, sw *sceneWork) (bool, error) {
		sc := sw.find(scene)
		if sc == nil {
			return false, nil
		}
		src, dst := sc.Public, sc.Private
		if toPublic {
			src, dst = sc.Private, sc.Public
		}
		updated := false
		place := func(list func(*sceneSide) *[]uuid.UUID, id uuid.UUID) bool {
			from, to := list(src), list(dst)
			if slices.Contains(*from, id) {
				*from = withoutID(*from, id)
				if !slices.Contains(*to, id) {
					*to = append(*to, id)
				}
				updated = true
				return true
			}
			if !slices.Contains(*to, id) {
				*to = append(*to, id)
				updated = true
				return true
			}
			return false
		}
		if npc != nil && place(func(s *sceneSide) *[]uuid.UUID { return &s.NpcIDs }, *npc) && toPublic {
			sw.seen = append(sw.seen, *npc)
		}
		if item != nil && place(func(s *sceneSide) *[]uuid.UUID { return &s.ItemIDs }, *item) && toPublic {
			sw.seen = append(sw.seen, *item)
		}
		if obstacle != nil {
			for i, ob := range src.Obstacles {
				if id := obstacleID(ob); id != nil && *id == *obstacle {
					src.Obstacles = append(src.Obstacles[:i:i], src.Obstacles[i+1:]...)
					dst.Obstacles = append(dst.Obstacles, ob)
					updated = true
					break
				}
			}
		}
		if !updated {
			return false, nil
		}
		return true, sw.recompute(ctx, sc)
	}), true
}

func parseMoveCharacter(m sceneMsg) (wsAction, bool) {
	scene, ok := m.id("scene_id")
	character, okC := m.id("character_id")
	if !ok || !okC {
		return wsAction{}, false
	}
	return sceneAction("move_character_to_scene", []string{"scenes"}, func(ctx context.Context, sw *sceneWork) (bool, error) {
		found := false
		for _, sc := range sw.scenes {
			if sc.ID == scene {
				if !slices.Contains(sc.CharacterIDs, character) {
					sc.CharacterIDs = append(sc.CharacterIDs, character)
				}
				found = true
			} else {
				sc.removeCharacter(character)
			}
			if err := sw.recompute(ctx, sc); err != nil {
				return false, err
			}
		}
		return found, nil
	}), true
}

func parseSceneData(m sceneMsg) (wsAction, bool) {
	scene, ok := m.id("scene_id")
	m.b.Object("data")
	if !ok || !m.b.Has("data") {
		return wsAction{}, false
	}
	raw := orderedText(m.b.Raw("data"))
	return sceneAction("update_scene_data", []string{"scenes"}, func(ctx context.Context, sw *sceneWork) (bool, error) {
		sc := sw.find(scene)
		if sc == nil {
			return false, nil
		}
		sc.Data = json.RawMessage(raw)
		return true, sw.recompute(ctx, sc)
	}), true
}

func parseSceneTime(m sceneMsg) (wsAction, bool) {
	scene, ok := m.id("scene_id")
	when, okT := reqStr(m.b, "time")
	if !ok || !okT {
		return wsAction{}, false
	}
	return sceneAction("set_scene_time", []string{"scenes"}, func(ctx context.Context, sw *sceneWork) (bool, error) {
		sc := sw.find(scene)
		if sc == nil {
			return false, nil
		}
		if when != "" && !pyFromISO(when) {
			return false, nil
		}
		sc.Datetime = &when
		return true, sw.recompute(ctx, sc)
	}), true
}

// newScene — пустая сцена на месте: имя, данные от правил, время игры и кнопки ходов.
func (sw *sceneWork) newScene(ctx context.Context, name string, location uuid.UUID, parent *sceneInner) (*sceneInner, error) {
	var when *string
	if parent != nil && parent.Datetime != nil && *parent.Datetime != "" {
		when = parent.Datetime
	} else {
		var err error
		if when, err = sw.s.sessionGameTime(ctx, sw.w); err != nil {
			return nil, err
		}
	}
	sc := &sceneInner{ID: uuid.New(), Name: name, Data: sw.s.newSceneData(ctx, sw.w.rule), LocationID: location,
		CharacterIDs: []uuid.UUID{}, Public: newSide(), Private: newSide(), Containers: []*sceneBucket{},
		Canvases: []*sceneCanvas{}, PlayerCanvas: orderedUUIDs{}, Datetime: when, InTopRow: parent == nil,
		AvailableActionsByRole: json.RawMessage("{}")}
	if parent != nil {
		id := parent.ID
		sc.ParentSceneID = &id
	}
	// _default_row_flags: контейнер корня заводится при чтении модели.
	sc.Containers = []*sceneBucket{{LocationID: location, CharacterIDs: []uuid.UUID{}, Public: newSide(), Private: newSide()}}
	return sc, sw.recompute(ctx, sc)
}

func parseAddScene(m sceneMsg) (wsAction, bool) {
	location, ok := m.id("location_id")
	if !ok {
		return wsAction{}, false
	}
	return sceneAction("add_scene", []string{"scenes", "locations"}, func(ctx context.Context, sw *sceneWork) (bool, error) {
		if !sw.w.has("location", location) {
			return false, nil
		}
		names := map[string]bool{}
		for _, sc := range sw.scenes {
			names[sc.Name] = true
		}
		name := ""
		for i := range 1000 {
			if tmp := fmt.Sprintf("Сцена %d", i+1); !names[tmp] {
				name = tmp
				break
			}
		}
		sc, err := sw.newScene(ctx, name, location, nil)
		if err != nil {
			return false, err
		}
		sw.scenes = append(sw.scenes, sc)
		sw.seen = append(sw.seen, location)
		return true, nil
	}), true
}

func parseSceneLocation(m sceneMsg) (wsAction, bool) {
	scene, ok := m.id("scene_id")
	location, okL := m.id("location_id")
	if !ok || !okL {
		return wsAction{}, false
	}
	return sceneAction("set_scene_location", []string{"scenes", "locations"}, func(ctx context.Context, sw *sceneWork) (bool, error) {
		sc := sw.find(scene)
		if sc == nil || !sw.w.has("location", location) {
			return false, nil
		}
		sc.switchRoot(location, newSide())
		sw.seen = append(sw.seen, location)
		return true, sw.recompute(ctx, sc)
	}), true
}

func parseDelScene(m sceneMsg) (wsAction, bool) {
	scene, ok := m.id("scene_id")
	slot := m.b.Literal("slot", []string{"top", "subscene"}, true)
	if !ok {
		return wsAction{}, false
	}
	where := ""
	if slot != nil {
		where = *slot
	}
	return sceneAction("del_scene", []string{"scenes", "actions"}, func(ctx context.Context, sw *sceneWork) (bool, error) {
		return sw.delScene(scene, where), nil
	}), true
}

// delScene — del_scene: убрать сцену (или только один её ряд) вместе с её ходами.
func (sw *sceneWork) delScene(scene uuid.UUID, where string) bool {
	sc := sw.find(scene)
	if sc == nil {
		return false
	}
	// Один объект, два виджета: убираем только тот ряд, из которого удалили.
	if where == "top" && sc.ParentSceneID != nil && sc.InTopRow {
		sc.InTopRow, sc.Expanded = false, false
		return true
	}
	if where == "subscene" && sc.ParentSceneID != nil && sc.InTopRow {
		sc.ParentSceneID = nil
		return true
	}
	// Подсцены удалённой сцены: с персонажами — в верхний ряд, пустые уходят следом.
	gone := map[uuid.UUID]bool{scene: true}
	for {
		var orphans []*sceneInner
		for _, s := range sw.scenes {
			if s.ParentSceneID != nil && gone[*s.ParentSceneID] && !gone[s.ID] {
				orphans = append(orphans, s)
			}
		}
		if len(orphans) == 0 {
			break
		}
		for _, child := range orphans {
			if child.InTopRow || len(child.CharacterIDs) > 0 {
				child.ParentSceneID, child.InTopRow = nil, true
			} else {
				gone[child.ID] = true
			}
		}
	}
	kept := []*sceneInner{}
	for _, s := range sw.scenes {
		if !gone[s.ID] {
			kept = append(kept, s)
		}
	}
	sw.scenes = kept
	if sw.goneScenes == nil {
		sw.goneScenes = map[uuid.UUID]bool{}
	}
	for id := range gone {
		sw.goneScenes[id] = true
	}
	all := sw.goneScenes
	sw.actions = func(list []ordered) ([]ordered, bool) {
		out := []ordered{}
		for _, a := range list {
			if id, ok := a.rowID("scene_id"); ok && all[id] {
				continue
			}
			out = append(out, a)
		}
		return out, true
	}
	return true
}

// forget — forget_object: удалённый объект уходит из всех сцен: сцены его локации, списки,
// подлокации и фишки на холстах.
func (sw *sceneWork) forget(object uuid.UUID) bool {
	changed := false
	var ids []uuid.UUID
	for _, sc := range sw.scenes {
		if sc.LocationID == object {
			ids = append(ids, sc.ID)
		}
	}
	for _, id := range ids {
		if sw.delScene(id, "") {
			changed = true
		}
	}
	drop := func(list []uuid.UUID) []uuid.UUID {
		kept := list[:0:0]
		for _, id := range list {
			if id != object {
				kept = append(kept, id)
			}
		}
		if len(kept) != len(list) {
			changed = true
			return kept
		}
		return list
	}
	side := func(sd *sceneSide) {
		if sd == nil {
			return
		}
		sd.NpcIDs, sd.ItemIDs, sd.ObstacleIDs = drop(sd.NpcIDs), drop(sd.ItemIDs), drop(sd.ObstacleIDs)
		kept := sd.Obstacles[:0:0]
		for _, raw := range sd.Obstacles {
			var o struct {
				ID string `json:"id"`
			}
			if json.Unmarshal(raw, &o) == nil {
				if id, ok := pyUUID(o.ID); ok && id == object {
					continue
				}
			}
			kept = append(kept, raw)
		}
		if len(kept) != len(sd.Obstacles) {
			sd.Obstacles, changed = kept, true
		}
	}
	for _, sc := range sw.scenes {
		sc.CharacterIDs = drop(sc.CharacterIDs)
		side(sc.Public)
		side(sc.Private)
		for _, c := range sc.Containers {
			c.CharacterIDs = drop(c.CharacterIDs)
			side(c.Public)
			side(c.Private)
		}
		for _, cv := range sc.Canvases {
			kept := cv.Tokens[:0:0]
			for _, t := range cv.Tokens {
				if t.EntityID != object {
					kept = append(kept, t)
				}
			}
			if len(kept) != len(cv.Tokens) {
				cv.Tokens, changed = kept, true
			}
		}
	}
	return changed
}

// syncSubscenes — sync_subscenes_from_locations: у открытых сцен — подсцены новых подлокаций.
func (sw *sceneWork) syncSubscenes(ctx context.Context) (bool, error) {
	created := false
	for _, sc := range slices.Clone(sw.scenes) {
		made, err := sw.appendChildScenes(ctx, sc)
		if err != nil {
			return false, err
		}
		for _, c := range made {
			sw.seen = append(sw.seen, c.LocationID)
			created = true
		}
	}
	return created, nil
}

// childLocations — _child_location_ids: прямые подлокации и цели полигонов карты, без повторов.
func (sw *sceneWork) childLocations(ctx context.Context, parent uuid.UUID) ([]innerLocation, map[uuid.UUID]innerLocation, error) {
	all, err := sw.rules.allLocations(ctx)
	if err != nil {
		return nil, nil, err
	}
	index := map[uuid.UUID]innerLocation{}
	for _, l := range all {
		index[l.ID] = l
	}
	loc, ok := index[parent]
	if !ok {
		return nil, index, nil
	}
	seen := map[uuid.UUID]bool{}
	var out []innerLocation
	for _, l := range all {
		if l.ParentLocationID != nil && *l.ParentLocationID == loc.ID && !seen[l.ID] {
			seen[l.ID] = true
			out = append(out, l)
		}
	}
	for _, mo := range loc.MapObjects {
		if mo.TargetLocationID != nil && !seen[*mo.TargetLocationID] {
			seen[*mo.TargetLocationID] = true
			if target, ok := index[*mo.TargetLocationID]; ok {
				out = append(out, target)
			} else {
				out = append(out, innerLocation{ID: *mo.TargetLocationID})
			}
		}
	}
	return out, index, nil
}

// appendChildScenes — _append_missing_child_scenes: недостающие подсцены, в конец списка.
func (sw *sceneWork) appendChildScenes(ctx context.Context, parent *sceneInner) ([]*sceneInner, error) {
	children, index, err := sw.childLocations(ctx, parent.LocationID)
	if err != nil || children == nil {
		return nil, err
	}
	existing := map[uuid.UUID]bool{}
	names := map[string]bool{}
	for _, sc := range sw.scenes {
		if sc.ParentSceneID != nil && *sc.ParentSceneID == parent.ID {
			existing[sc.LocationID] = true
		}
		names[sc.Name] = true
	}
	var created []*sceneInner
	for _, child := range children {
		if child.ID == parent.LocationID || existing[child.ID] {
			continue
		}
		loc, ok := index[child.ID]
		if !ok {
			continue
		}
		base := loc.Name
		if base == "" {
			base = loc.ID.String()
		}
		name := base
		for n := 2; names[name]; n++ {
			name = fmt.Sprintf("%s (%d)", base, n)
		}
		names[name] = true
		sc, err := sw.newScene(ctx, name, child.ID, parent)
		if err != nil {
			return nil, err
		}
		created = append(created, sc)
		existing[child.ID] = true
	}
	sw.scenes = append(sw.scenes, created...)
	return created, nil
}

func parseExpandScene(m sceneMsg) (wsAction, bool) {
	scene, ok := m.id("scene_id")
	if !ok {
		return wsAction{}, false
	}
	return sceneAction("scene_expand", []string{"scenes"}, func(ctx context.Context, sw *sceneWork) (bool, error) {
		sc := sw.find(scene)
		if sc == nil {
			return false, nil
		}
		changed := false
		// Подсцена раскрывается в верхний ряд тем же объектом, без второй сцены.
		if sc.ParentSceneID != nil && !sc.InTopRow {
			sc.InTopRow, changed = true, true
		}
		if !sc.Expanded {
			sc.Expanded, changed = true, true
		}
		created, err := sw.appendChildScenes(ctx, sc)
		if err != nil {
			return false, err
		}
		if len(created) == 0 && !changed {
			return false, nil
		}
		for _, c := range created {
			sw.seen = append(sw.seen, c.LocationID)
		}
		return true, nil
	}), true
}

func parseCollapseScene(m sceneMsg) (wsAction, bool) {
	scene, ok := m.id("scene_id")
	if !ok {
		return wsAction{}, false
	}
	return sceneAction("scene_collapse", []string{"scenes", "actions"}, func(ctx context.Context, sw *sceneWork) (bool, error) {
		parent := sw.find(scene)
		if parent == nil {
			return false, nil
		}
		var children []*sceneInner
		for _, s := range sw.scenes {
			if s.ParentSceneID != nil && *s.ParentSceneID == scene {
				children = append(children, s)
			}
		}
		if len(children) == 0 {
			return false, nil
		}
		pubNpc, pubItem := idSet(parent.Public.NpcIDs), idSet(parent.Public.ItemIDs)
		privNpc, privItem := idSet(parent.Private.NpcIDs), idSet(parent.Private.ItemIDs)
		obIDs := map[uuid.UUID]bool{}
		for _, ob := range parent.Private.Obstacles {
			if id := obstacleID(ob); id != nil {
				obIDs[*id] = true
			}
		}
		var removable []*sceneInner
		for _, c := range children {
			if c.InTopRow {
				c.ParentSceneID = nil
			} else {
				removable = append(removable, c)
			}
		}
		gone := map[uuid.UUID]bool{}
		for _, c := range removable {
			gone[c.ID] = true
		}
		parent.Expanded = false
		addIDs := func(dst *[]uuid.UUID, have map[uuid.UUID]bool, src []uuid.UUID) {
			for _, id := range src {
				if !have[id] {
					*dst = append(*dst, id)
					have[id] = true
				}
			}
		}
		addObstacles := func(dst *[]json.RawMessage, src []json.RawMessage) {
			for _, ob := range src {
				id := obstacleID(ob)
				key := uuid.Nil
				if id != nil {
					key = *id
				}
				if !obIDs[key] {
					*dst = append(*dst, ob)
					obIDs[key] = true
				}
			}
		}
		for _, c := range removable {
			for _, ch := range c.CharacterIDs {
				if !slices.Contains(parent.CharacterIDs, ch) {
					parent.CharacterIDs = append(parent.CharacterIDs, ch)
				}
			}
			addIDs(&parent.Public.NpcIDs, pubNpc, c.Public.NpcIDs)
			addIDs(&parent.Public.ItemIDs, pubItem, c.Public.ItemIDs)
			addObstacles(&parent.Public.Obstacles, c.Public.Obstacles)
			addIDs(&parent.Private.NpcIDs, privNpc, c.Private.NpcIDs)
			addIDs(&parent.Private.ItemIDs, privItem, c.Private.ItemIDs)
			addObstacles(&parent.Private.Obstacles, c.Private.Obstacles)
		}
		kept := []*sceneInner{}
		for _, s := range sw.scenes {
			if !gone[s.ID] {
				kept = append(kept, s)
			}
		}
		// Незаконченные ходы схлопнутых сцен продолжаются в родителе.
		sw.actions = func(list []ordered) ([]ordered, bool) {
			for i, a := range list {
				if id, ok := a.rowID("scene_id"); ok && gone[id] {
					list[i] = a.set("scene_id", scene.String())
				}
			}
			return list, true
		}
		if err := sw.recompute(ctx, parent); err != nil {
			return false, err
		}
		sw.scenes = kept
		return true, nil
	}), true
}

func idSet(list []uuid.UUID) map[uuid.UUID]bool {
	out := make(map[uuid.UUID]bool, len(list))
	for _, id := range list {
		out[id] = true
	}
	return out
}
