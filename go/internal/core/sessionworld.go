package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/redis/go-redis/v9"
)

// Мир идущей игры, как его видит get_inner у Python (managers/session/data_manager.py): состояние
// стола из Redis, сцены, ходы, журнал и очередь звука из Postgres, объекты — из запущенного сценария.
// Зона видимости участника — набор id в visibility_member (services/visibility_service.py).

// liveWorld — то, что нужно, чтобы решить, кому что видно. Тела объектов собираются отдельно.
type liveWorld struct {
	session  uuid.UUID
	launched *uuid.UUID
	scenario uuid.UUID // запущенный сценарий: runtime.scenario_id
	rule     string
	master   uuid.UUID
	players  []livePlayer
	showAll  bool // show_action_to_everyone
	mergeAll bool // merge_scenes_for_players
	// sessionTags — settings.session_tags: теги игры, которые получает новое препятствие.
	sessionTags []string
	audioMode   string

	// Списки рабочего состояния — тела как у SceneInner, ActionRecord и прочих, по порядку.
	scenes, actions, logs, audio []map[string]any
	scenesStored                 bool    // сцены лежат в session_scene, а не только в документе Redis
	docLists                     bool    // в документе Redis ещё есть списки, которые Python перенесёт в базу
	logsStored                   bool    // журнал лежит в session_log_line или пуст и в документе
	currentTime                  *string // timeline.current_time

	// Объекты сценария по порядку, как их отдаёт selectinload: в порядке строк таблицы.
	ids       map[string][]uuid.UUID
	noteOwner map[uuid.UUID]*uuid.UUID
}

type livePlayer struct {
	user        *uuid.UUID
	characterID *uuid.UUID  // player.character_id
	characters  []uuid.UUID // character.id и character_id игрока
}

// liveLists — поле сессии с его списком (object_bodies._LISTS).
var liveLists = map[string]string{
	"player_character": "characters", "npc": "npcs", "game_item": "items", "location": "locations",
	"obstacle": "obstacles", "note": "notes", "story_beat": "story_beats", "scene": "scenes",
	"action": "actions", "log": "logs", "audio_queue": "audio_queue",
}

// pyUUID — UUID(str(value)) у Python: urn:, uuid:, фигурные скобки и дефисы где угодно.
func pyUUID(v any) (uuid.UUID, bool) {
	text, ok := v.(string)
	if !ok {
		return uuid.Nil, false
	}
	text = strings.ReplaceAll(strings.ReplaceAll(text, "urn:", ""), "uuid:", "")
	text = strings.ReplaceAll(strings.Trim(text, "{}"), "-", "")
	if len(text) != 32 {
		return uuid.Nil, false
	}
	id, err := uuid.Parse(text)
	return id, err == nil
}

func uidOf(v any) *uuid.UUID {
	if id, ok := pyUUID(v); ok {
		return &id
	}
	return nil
}

func idOf(body map[string]any) string {
	if body == nil {
		return ""
	}
	if id := uidOf(body["id"]); id != nil {
		return id.String()
	}
	return ""
}

func asMap(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func asList(v any) []any {
	l, _ := v.([]any)
	return l
}

// sessionKey — ключ мира в Redis: у подхода свой, по запущенному сценарию.
func sessionKey(session uuid.UUID, launched *uuid.UUID) string {
	if launched != nil {
		return "launched:" + launched.String()
	}
	return "session:" + session.String()
}

// loadLive — мир игры; nil — его нет в Redis (игра не идёт или уже закрыта).
func (s *Server) loadLive(ctx context.Context, session uuid.UUID) (*liveWorld, error) {
	var launched *uuid.UUID
	err := s.DB.QueryRow(ctx, `SELECT launched_scenario_id FROM game_session WHERE id = $1`, session).Scan(&launched)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	raw, err := s.Redis.Do(ctx, "JSON.GET", sessionKey(session, launched)).Text()
	if errors.Is(err, redis.Nil) || err == nil && (raw == "" || raw == "null") {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var doc struct {
		ScenarioID any    `json:"scenario_id"`
		RuleIDStr  string `json:"rule_id_str"`
		Master     struct {
			ID any `json:"id"`
		} `json:"master"`
		Players []struct {
			User        map[string]any `json:"user"`
			CharacterID any            `json:"character_id"`
			Character   any            `json:"character"`
		} `json:"players"`
		Settings map[string]any `json:"settings"`
		Timeline *struct {
			CurrentTime *string `json:"current_time"`
		} `json:"timeline"`
		Scenes     []any `json:"scenes"`
		Actions    []any `json:"actions"`
		Logs       []any `json:"logs"`
		AudioQueue []any `json:"audio_queue"`
		MapOverlay []any `json:"map_overlays"`
	}
	if err := decodeNumbers([]byte(raw), &doc); err != nil {
		return nil, fmt.Errorf("мир игры %s: %w", session, err)
	}
	w := &liveWorld{session: session, launched: launched, rule: doc.RuleIDStr, audioMode: "local"}
	if doc.Timeline != nil {
		w.currentTime = doc.Timeline.CurrentTime
	}
	scenario, ok := pyUUID(doc.ScenarioID)
	if !ok {
		return nil, fmt.Errorf("мир игры %s без сценария", session)
	}
	w.scenario = scenario
	w.docLists = len(doc.Scenes) > 0 || len(doc.Actions) > 0 || len(doc.Logs) > 0 || len(doc.AudioQueue) > 0 ||
		len(doc.MapOverlay) > 0 || doc.Timeline == nil
	if m := uidOf(doc.Master.ID); m != nil {
		w.master = *m
	}
	for _, p := range doc.Players {
		lp := livePlayer{}
		if p.User != nil {
			lp.user = uidOf(p.User["id"])
		}
		if c := asMap(p.Character); c != nil {
			if id := uidOf(c["id"]); id != nil {
				lp.characters = append(lp.characters, *id)
			}
		}
		if id := uidOf(p.CharacterID); id != nil {
			lp.characters = append(lp.characters, *id)
			lp.characterID = id
		}
		w.players = append(w.players, lp)
	}
	if doc.Settings != nil {
		w.showAll = truthy(doc.Settings["show_action_to_everyone"])
		w.mergeAll = truthy(doc.Settings["merge_scenes_for_players"])
		for _, t := range asList(doc.Settings["session_tags"]) {
			if tag, ok := t.(string); ok {
				w.sessionTags = append(w.sessionTags, tag)
			}
		}
		if mode, ok := doc.Settings["audio_mode"].(string); ok {
			w.audioMode = mode
		}
	}
	lists := []struct {
		target   *[]map[string]any
		table    string
		position string
		fallback []any
	}{
		{&w.scenes, "session_scene", "0", doc.Scenes},
		{&w.actions, "session_action", "0", doc.Actions},
		{&w.logs, "session_log_line", "0", doc.Logs},
		{&w.audio, "session_audio_queue", "position", doc.AudioQueue},
	}
	for _, l := range lists {
		got, err := s.sessionObjects(ctx, session, l.table, l.position)
		if err != nil {
			return nil, err
		}
		if l.table == "session_scene" {
			// Python переносит сцены из документа в базу при первом чтении. Пока он этого
			// не сделал, сценами занимается он.
			w.scenesStored = got != nil || len(l.fallback) == 0
		}
		if l.table == "session_log_line" {
			w.logsStored = got != nil || len(l.fallback) == 0
		}
		if got == nil {
			for _, x := range l.fallback {
				if m := asMap(x); m != nil && m["id"] != nil && m["id"] != "" {
					got = append(got, m)
				}
			}
		}
		*l.target = got
	}
	for i, sc := range w.scenes {
		w.scenes[i] = normalizeScene(sc)
	}
	for i, a := range w.actions {
		w.actions[i] = normalizeAction(a)
	}
	if err := s.loadWorldIDs(ctx, w); err != nil {
		return nil, err
	}
	return w, nil
}

// sessionObjects — строки рабочего состояния (SessionObjectStore.load); nil — строк нет.
func (s *Server) sessionObjects(ctx context.Context, session uuid.UUID, table, position string) ([]map[string]any, error) {
	rows, err := s.DB.Query(ctx, `SELECT body::text FROM `+table+` WHERE session_id = $1
		ORDER BY coalesce((body->>'_position')::numeric, `+position+`), ctid`, session)
	if err != nil {
		return nil, err
	}
	bodies, err := pgx.CollectRows(rows, pgx.RowTo[*string])
	if err != nil || len(bodies) == 0 {
		return nil, err
	}
	out := make([]map[string]any, 0, len(bodies))
	for _, b := range bodies {
		var m map[string]any
		if b != nil && decodeNumbers([]byte(*b), &m) == nil && m != nil {
			delete(m, "_position")
			out = append(out, m)
		}
	}
	return out, nil
}

// loadWorldIDs — id объектов сценария по спискам сессии. Предметы — только свободные (_free_items).
func (s *Server) loadWorldIDs(ctx context.Context, w *liveWorld) error {
	w.ids = map[string][]uuid.UUID{}
	queries := map[string]string{
		// scenario.characters у Python идёт индексом связки: порядок строк character_scenario,
		// а не самих персонажей — строка персонажа переезжает при каждой правке.
		"player_character": `SELECT pc.id FROM player_character pc JOIN character_scenario cs ON cs.character_id = pc.id
			WHERE cs.scenario_id = $1 ORDER BY cs.ctid`,
		"npc": `SELECT id FROM npc WHERE scenario_id = $1 ORDER BY ctid`,
		"game_item": `SELECT g.id FROM game_item g WHERE g.scenario_id = $1
			AND NOT EXISTS (SELECT 1 FROM item_ownership o WHERE o.item_id = g.id)
			AND NOT EXISTS (SELECT 1 FROM inventory_item l WHERE l.item_id = g.id) ORDER BY g.ctid`,
		"location":   `SELECT id FROM location WHERE scenario_id = $1 ORDER BY ctid`,
		"obstacle":   `SELECT id FROM obstacle WHERE scenario_id = $1 ORDER BY ctid`,
		"story_beat": `SELECT id FROM story_beat WHERE scenario_id = $1 ORDER BY ctid`,
	}
	for kind, sql := range queries {
		rows, err := s.DB.Query(ctx, sql, w.scenario)
		if err != nil {
			return err
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
		if err != nil {
			return err
		}
		w.ids[kind] = ids
	}
	rows, err := s.DB.Query(ctx, `SELECT id, owner_user_id FROM note WHERE scenario_id = $1 ORDER BY ctid`, w.scenario)
	if err != nil {
		return err
	}
	w.noteOwner = map[uuid.UUID]*uuid.UUID{}
	for rows.Next() {
		var id uuid.UUID
		var owner *uuid.UUID
		if err := rows.Scan(&id, &owner); err != nil {
			rows.Close()
			return err
		}
		w.ids["note"] = append(w.ids["note"], id)
		w.noteOwner[id] = owner
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for kind, list := range map[string][]map[string]any{"scene": w.scenes, "action": w.actions, "log": w.logs, "audio_queue": w.audio} {
		for _, body := range list {
			if id := uidOf(body["id"]); id != nil {
				w.ids[kind] = append(w.ids[kind], *id)
			}
		}
	}
	return nil
}

func (w *liveWorld) isPlayer(user uuid.UUID) bool {
	for _, p := range w.players {
		if p.user != nil && *p.user == user {
			return true
		}
	}
	return false
}

// charactersOf — character_ids_for_user.
func (w *liveWorld) charactersOf(user uuid.UUID) map[uuid.UUID]bool {
	out := map[uuid.UUID]bool{}
	for _, p := range w.players {
		if p.user == nil || *p.user != user {
			continue
		}
		for _, c := range p.characters {
			out[c] = true
		}
	}
	return out
}

func (w *liveWorld) has(kind string, id uuid.UUID) bool {
	return slices.Contains(w.ids[kind], id)
}

func (w *liveWorld) runtimeList(kind string) []map[string]any {
	switch kind {
	case "scene":
		return w.scenes
	case "action":
		return w.actions
	case "log":
		return w.logs
	case "audio_queue":
		return w.audio
	}
	return nil
}

func (w *liveWorld) find(kind string, id uuid.UUID) map[string]any {
	for _, body := range w.runtimeList(kind) {
		if idOf(body) == id.String() {
			return body
		}
	}
	return nil
}

// ── нормализация тел, как их пересобирает pydantic ─────────────────────────────

func keyOr(m map[string]any, key string, def any) any {
	if v, ok := m[key]; ok {
		return v
	}
	return def
}

func listOrEmpty(v any) []any {
	if l := asList(v); l != nil {
		return l
	}
	return []any{}
}

// sceneElements — SceneElementsInner: obstacle_ids берутся из препятствий, если пусты.
func sceneElements(v any) map[string]any {
	m := asMap(v)
	if m == nil {
		m = map[string]any{}
	}
	out := map[string]any{
		"npc_ids":      listOrEmpty(m["npc_ids"]),
		"item_ids":     listOrEmpty(m["item_ids"]),
		"obstacle_ids": listOrEmpty(m["obstacle_ids"]),
		"obstacles":    listOrEmpty(m["obstacles"]),
	}
	if len(asList(m["obstacle_ids"])) == 0 {
		ids := []any{}
		for _, ob := range listOrEmpty(m["obstacles"]) {
			if o := asMap(ob); o != nil && o["id"] != nil && o["id"] != "" {
				ids = append(ids, o["id"])
			}
		}
		out["obstacle_ids"] = ids
	}
	obstacles := []any{}
	for _, ob := range out["obstacles"].([]any) {
		if o := asMap(ob); o != nil {
			obstacles = append(obstacles, map[string]any{
				"name": o["name"], "tags": o["tags"], "description_for_master": o["description_for_master"],
				"description_for_players": o["description_for_players"], "data": keyOr(o, "data", nil),
				"id": o["id"],
			})
		}
	}
	out["obstacles"] = obstacles
	return out
}

// pyFloatValue — число в поле float у pydantic: 3 → 3.0.
func pyFloatValue(v any) any {
	if n, ok := v.(json.Number); ok {
		if f, err := n.Float64(); err == nil {
			return pyFloat(f)
		}
	}
	return v
}

// normalizeScene — SceneInner.model_validate(...).model_dump(mode="json").
func normalizeScene(raw map[string]any) map[string]any {
	parent := keyOr(raw, "parent_scene_id", nil)
	inTop, ok := raw["in_top_row"]
	if !ok {
		inTop = parent == nil
	}
	containers := asList(raw["containers"])
	if len(containers) == 0 && truthy(raw["location_id"]) {
		containers = []any{map[string]any{
			"location_id": raw["location_id"], "character_ids": listOrEmpty(raw["character_ids"]),
			"public": keyOr(raw, "public", map[string]any{}), "private": keyOr(raw, "private", map[string]any{}),
		}}
	}
	buckets := []any{}
	for _, c := range containers {
		b := asMap(c)
		if b == nil {
			continue
		}
		buckets = append(buckets, map[string]any{
			"location_id": b["location_id"], "character_ids": listOrEmpty(b["character_ids"]),
			"public": sceneElements(b["public"]), "private": sceneElements(b["private"]),
		})
	}
	canvases := []any{}
	for _, c := range asList(raw["canvases"]) {
		cv := asMap(c)
		if cv == nil {
			continue
		}
		tokens := []any{}
		for _, t := range asList(cv["tokens"]) {
			tk := asMap(t)
			if tk == nil {
				continue
			}
			tokens = append(tokens, map[string]any{
				"entity_type": tk["entity_type"], "entity_id": tk["entity_id"],
				"col": keyOr(tk, "col", 0), "row": keyOr(tk, "row", 0),
				"span_w": keyOr(tk, "span_w", 1), "span_h": keyOr(tk, "span_h", 1),
				"x": pyFloatValue(keyOr(tk, "x", nil)), "y": pyFloatValue(keyOr(tk, "y", nil)),
			})
		}
		canvases = append(canvases, map[string]any{
			"id": cv["id"], "location_id": cv["location_id"], "name": keyOr(cv, "name", ""),
			"tokens": tokens, "mask_ids": listOrEmpty(cv["mask_ids"]), "grid_on": keyOr(cv, "grid_on", false),
		})
	}
	data := asMap(raw["data"])
	if data == nil {
		data = map[string]any{}
	}
	actions := asMap(raw["available_actions_by_role"])
	if actions == nil {
		actions = map[string]any{}
	}
	playerCanvas := asMap(raw["player_canvas"])
	if playerCanvas == nil {
		playerCanvas = map[string]any{}
	}
	return map[string]any{
		"id": raw["id"], "name": raw["name"], "data": data, "location_id": raw["location_id"],
		"character_ids": listOrEmpty(raw["character_ids"]),
		"public":        sceneElements(raw["public"]), "private": sceneElements(raw["private"]),
		"containers": buckets, "canvases": canvases,
		"shown_canvas_id": keyOr(raw, "shown_canvas_id", nil), "player_canvas": playerCanvas,
		"parent_scene_id": parent, "expanded": keyOr(raw, "expanded", false), "in_top_row": inTop,
		"show_parent_scene_map":     keyOr(raw, "show_parent_scene_map", false),
		"merge_subscenes":           keyOr(raw, "merge_subscenes", false),
		"sublocation_of_scene_id":   keyOr(raw, "sublocation_of_scene_id", nil),
		"datetime":                  keyOr(raw, "datetime", nil),
		"available_actions_by_role": actions,
	}
}

// normalizeAction — поля ActionRecord: недостающие — по умолчанию, лишние не уходят.
func normalizeAction(raw map[string]any) map[string]any {
	participants := asMap(raw["participants"])
	if participants == nil {
		participants = map[string]any{"gmUserId": nil, "initiatorUserId": nil, "participants": []any{}, "placeholders": map[string]any{}}
	}
	workflow := asMap(raw["workflow"])
	if workflow == nil {
		workflow = map[string]any{}
	}
	return map[string]any{
		"id": raw["id"], "actionKey": raw["actionKey"], "can_close": keyOr(raw, "can_close", false),
		"status": keyOr(raw, "status", "active"), "tags": keyOr(raw, "tags", nil),
		"scene_id": raw["scene_id"], "participants": participants,
		"participantIds": listOrEmpty(raw["participantIds"]), "workflow": workflow,
		"issues": listOrEmpty(raw["issues"]), "lastError": keyOr(raw, "lastError", nil),
		"sessionPatch": keyOr(raw, "sessionPatch", nil),
	}
}

// ── зона видимости ─────────────────────────────────────────────────────────────

type objKey struct {
	kind string
	id   uuid.UUID
}

func uidList(v any) []uuid.UUID {
	var out []uuid.UUID
	for _, x := range asList(v) {
		if id := uidOf(x); id != nil {
			out = append(out, *id)
		}
	}
	return out
}

// addSceneMembers — _add_scene_members: НПС, предметы и препятствия сторон сцены.
func addSceneMembers(wanted map[objKey]bool, scene map[string]any, publicOnly bool) {
	sides := []string{"public", "private"}
	if publicOnly {
		sides = sides[:1]
	}
	for _, name := range sides {
		side := asMap(scene[name])
		if side == nil {
			continue
		}
		for _, id := range uidList(side["npc_ids"]) {
			wanted[objKey{"npc", id}] = true
		}
		for _, id := range uidList(side["item_ids"]) {
			wanted[objKey{"game_item", id}] = true
		}
		for _, id := range uidList(side["obstacle_ids"]) {
			wanted[objKey{"obstacle", id}] = true
		}
		for _, ob := range asList(side["obstacles"]) {
			if id := uidOf(asMap(ob)["id"]); id != nil {
				wanted[objKey{"obstacle", *id}] = true
			}
		}
	}
}

// mergedFamily — merged_family_scene_ids: семьи сцен с «объединять подсцены», где есть свои сцены.
func mergedFamily(scenes []map[string]any, own map[uuid.UUID]bool) map[uuid.UUID]bool {
	children := map[uuid.UUID][]uuid.UUID{}
	for _, sc := range scenes {
		if parent := uidOf(sc["parent_scene_id"]); parent != nil {
			if id := uidOf(sc["id"]); id != nil {
				children[*parent] = append(children[*parent], *id)
			}
		}
	}
	out := map[uuid.UUID]bool{}
	for _, sc := range scenes {
		if !truthy(sc["merge_subscenes"]) {
			continue
		}
		root := uidOf(sc["id"])
		if root == nil {
			continue
		}
		family, stack := map[uuid.UUID]bool{}, []uuid.UUID{*root}
		for len(stack) > 0 {
			current := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if family[current] {
				continue
			}
			family[current] = true
			stack = append(stack, children[current]...)
		}
		mine := false
		for id := range family {
			if own[id] {
				mine = true
			}
		}
		if mine {
			for id := range family {
				out[id] = true
			}
		}
	}
	for id := range own {
		delete(out, id)
	}
	return out
}

// wanted — wanted_ids: мастер видит сценарий целиком, игрок — свои сцены, заметки и ходы.
func (w *liveWorld) wanted(master bool, user uuid.UUID, chars map[uuid.UUID]bool) map[objKey]bool {
	out := map[objKey]bool{}
	add := func(kind string, id *uuid.UUID) {
		if id != nil {
			out[objKey{kind, *id}] = true
		}
	}
	if master {
		for _, kind := range []string{"player_character", "npc", "game_item", "location", "obstacle", "note", "story_beat"} {
			for _, id := range w.ids[kind] {
				out[objKey{kind, id}] = true
			}
		}
		for _, sc := range w.scenes {
			add("scene", uidOf(sc["id"]))
			addSceneMembers(out, sc, false)
		}
		for _, kind := range []string{"action", "log", "audio_queue"} {
			for _, id := range w.ids[kind] {
				out[objKey{kind, id}] = true
			}
		}
		return out
	}
	for _, id := range w.ids["player_character"] {
		if chars[id] {
			out[objKey{"player_character", id}] = true
		}
	}
	sceneChars := func(sc map[string]any) []uuid.UUID { return uidList(sc["character_ids"]) }
	own := map[uuid.UUID]bool{}
	for _, sc := range w.scenes {
		for _, c := range sceneChars(sc) {
			if chars[c] {
				if id := uidOf(sc["id"]); id != nil {
					own[*id] = true
				}
				break
			}
		}
	}
	merged := mergedFamily(w.scenes, own)
	if w.mergeAll {
		merged = map[uuid.UUID]bool{}
		for _, sc := range w.scenes {
			if id := uidOf(sc["id"]); id != nil && !own[*id] {
				merged[*id] = true
			}
		}
	}
	for _, sc := range w.scenes {
		members := sceneChars(sc)
		mine := false
		for _, c := range members {
			if chars[c] {
				mine = true
			}
		}
		id := uidOf(sc["id"])
		if !mine && (id == nil || !merged[*id]) {
			continue
		}
		add("scene", id)
		add("location", uidOf(sc["location_id"]))
		for _, c := range members {
			out[objKey{"player_character", c}] = true
		}
		addSceneMembers(out, sc, true)
	}
	for _, id := range w.ids["note"] {
		if owner := w.noteOwner[id]; owner != nil && *owner == user {
			out[objKey{"note", id}] = true
		}
	}
	if w.audioMode == "local" {
		for _, id := range w.ids["audio_queue"] {
			out[objKey{"audio_queue", id}] = true
		}
	}
	for _, a := range w.actions {
		raw := asList(a["participantIds"])
		mine := len(raw) == 0
		for _, p := range uidList(raw) {
			if p == user || chars[p] {
				mine = true
			}
		}
		tags := asList(a["tags"])
		shared := w.showAll && !slices.ContainsFunc(tags, func(t any) bool { return t == "hidden" })
		if shared || mine {
			add("action", uidOf(a["id"]))
		}
	}
	for _, body := range w.logs {
		// Что играло, видит мастер: игроку название трека бывает скрыто.
		if id := uidOf(body["id"]); id != nil && body["log_type"] != "audio" {
			out[objKey{"log", *id}] = true
		}
	}
	return out
}

// containerKeys — контейнеры и кошельки зоны: мастеру все в сценарии, игроку свои и открытые.
func (s *Server) containerKeys(ctx context.Context, w *liveWorld, master bool, chars map[uuid.UUID]bool) ([]objKey, error) {
	own := make([]uuid.UUID, 0, len(chars))
	for c := range chars {
		own = append(own, c)
	}
	var inventories, wallets string
	args := []any{w.scenario, own}
	if master {
		inventories = `SELECT id FROM inventory WHERE scenario_id = $1
			OR character_id IN (SELECT character_id FROM character_scenario WHERE scenario_id = $1)
			OR npc_id IN (SELECT id FROM npc WHERE scenario_id = $1)`
		wallets = `SELECT id FROM wallet WHERE character_id IN (SELECT character_id FROM character_scenario WHERE scenario_id = $1)`
		args = args[:1]
	} else {
		inventories = `SELECT id FROM inventory WHERE character_id = ANY($2) OR (scenario_id = $1 AND open_to_players)
			UNION SELECT inventory_id FROM inventory_participant WHERE participant_type = 'character' AND participant_id = ANY($2)`
		wallets = `SELECT id FROM wallet WHERE character_id = ANY($2) AND $1::uuid IS NOT NULL`
	}
	var out []objKey
	for kind, sql := range map[string]string{"inventory": inventories, "wallet": wallets} {
		rows, err := s.DB.Query(ctx, sql, args...)
		if err != nil {
			return nil, err
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
		if err != nil {
			return nil, err
		}
		for _, id := range ids {
			out = append(out, objKey{kind, id})
		}
	}
	return out, nil
}

var zoneLocks sync.Map // сессия+человек → *sync.Mutex: одну зону пересобирает один запрос

// rebuildZone — rebuild_for_user: зона пересобирается, ушедшее и появившееся пишется в журнал стола.
func (s *Server) rebuildZone(ctx context.Context, w *liveWorld, user uuid.UUID, master bool) error {
	lock, _ := zoneLocks.LoadOrStore(w.session.String()+user.String(), &sync.Mutex{})
	mu := lock.(*sync.Mutex)
	mu.Lock()
	defer mu.Unlock()

	chars := w.charactersOf(user)
	wanted := w.wanted(master, user, chars)
	extra, err := s.containerKeys(ctx, w, master, chars)
	if err != nil {
		return err
	}
	for _, k := range extra {
		wanted[k] = true
	}
	current, err := s.zone(ctx, w.session, user)
	if err != nil {
		return err
	}
	var goneT, addT []string
	var goneI, addI []uuid.UUID
	for k := range current {
		if !wanted[k] {
			goneT, goneI = append(goneT, k.kind), append(goneI, k.id)
		}
	}
	for k := range wanted {
		if !current[k] {
			addT, addI = append(addT, k.kind), append(addI, k.id)
		}
	}
	if len(goneT) == 0 && len(addT) == 0 {
		return nil
	}
	_, err = inTx(ctx, s, func(tx pgx.Tx) (struct{}, error) {
		if len(goneT) > 0 {
			if _, err := tx.Exec(ctx, `WITH gone AS (
					DELETE FROM visibility_member v USING unnest($3::text[], $4::uuid[]) AS x(t, i)
					WHERE v.session_id = $1 AND v.user_id = $2 AND v.object_type = x.t AND v.object_id = x.i
					RETURNING v.object_type, v.object_id)
				INSERT INTO object_change (object_type, object_id, version, op, session_id, changed_at)
				SELECT object_type, object_id, 0, 'gone', $1, now() FROM gone`,
				w.session, user, goneT, goneI); err != nil {
				return struct{}{}, err
			}
		}
		if len(addT) > 0 {
			// Рядом могла пересобрать ту же зону другая копия ядра: такая строка уже есть, журнал второй раз не пишем.
			if _, err := tx.Exec(ctx, `WITH added AS (
					INSERT INTO visibility_member (id, session_id, user_id, object_type, object_id)
					SELECT gen_random_uuid(), $1, $2, x.t, x.i FROM unnest($3::text[], $4::uuid[]) AS x(t, i)
					ON CONFLICT ON CONSTRAINT uq_visibility_member DO NOTHING
					RETURNING object_type, object_id)
				INSERT INTO object_change (object_type, object_id, version, op, session_id, changed_at)
				SELECT object_type, object_id, 0, 'appeared', $1, now() FROM added`,
				w.session, user, addT, addI); err != nil {
				return struct{}{}, err
			}
		}
		return struct{}{}, nil
	})
	return err
}

// zone — load_visible_keys.
func (s *Server) zone(ctx context.Context, session, user uuid.UUID) (map[objKey]bool, error) {
	rows, err := s.DB.Query(ctx, `SELECT object_type, object_id FROM visibility_member WHERE session_id = $1 AND user_id = $2`,
		session, user)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[objKey]bool{}
	for rows.Next() {
		var k objKey
		if err := rows.Scan(&k.kind, &k.id); err != nil {
			return nil, err
		}
		out[k] = true
	}
	return out, rows.Err()
}
