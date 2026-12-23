package core

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"reflect"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Сцена идущей игры — SceneInner (scheme/session/scene.py) как её пишет Python: те же поля,
// умолчания и порядок. Стороны сцены — указатели: у Python корень сцены и её контейнер после
// sync_scene_projection — один и тот же объект, и правка одного видна в другом.

type sceneSide struct {
	NpcIDs      []uuid.UUID       `json:"npc_ids"`
	ItemIDs     []uuid.UUID       `json:"item_ids"`
	ObstacleIDs []uuid.UUID       `json:"obstacle_ids"`
	Obstacles   []json.RawMessage `json:"obstacles"`
}

type sceneBucket struct {
	LocationID   uuid.UUID   `json:"location_id"`
	CharacterIDs []uuid.UUID `json:"character_ids"`
	Public       *sceneSide  `json:"public"`
	Private      *sceneSide  `json:"private"`
}

type sceneToken struct {
	EntityType string    `json:"entity_type"`
	EntityID   uuid.UUID `json:"entity_id"`
	Col        wholeInt  `json:"col"`
	Row        wholeInt  `json:"row"`
	SpanW      wholeInt  `json:"span_w"`
	SpanH      wholeInt  `json:"span_h"`
	X          *pyFloat  `json:"x"`
	Y          *pyFloat  `json:"y"`
}

type sceneCanvas struct {
	ID         uuid.UUID    `json:"id"`
	LocationID uuid.UUID    `json:"location_id"`
	Name       string       `json:"name"`
	Tokens     []sceneToken `json:"tokens"`
	MaskIDs    []uuid.UUID  `json:"mask_ids"`
	GridOn     bool         `json:"grid_on"`
}

type sceneInner struct {
	ID                     uuid.UUID       `json:"id"`
	Name                   string          `json:"name"`
	Data                   json.RawMessage `json:"data"`
	LocationID             uuid.UUID       `json:"location_id"`
	CharacterIDs           []uuid.UUID     `json:"character_ids"`
	Public                 *sceneSide      `json:"public"`
	Private                *sceneSide      `json:"private"`
	Containers             []*sceneBucket  `json:"containers"`
	Canvases               []*sceneCanvas  `json:"canvases"`
	ShownCanvasID          *uuid.UUID      `json:"shown_canvas_id"`
	PlayerCanvas           orderedUUIDs    `json:"player_canvas"`
	ParentSceneID          *uuid.UUID      `json:"parent_scene_id"`
	Expanded               bool            `json:"expanded"`
	InTopRow               bool            `json:"in_top_row"`
	ShowParentSceneMap     bool            `json:"show_parent_scene_map"`
	MergeSubscenes         bool            `json:"merge_subscenes"`
	SublocationOfSceneID   *uuid.UUID      `json:"sublocation_of_scene_id"`
	Datetime               *string         `json:"datetime"`
	AvailableActionsByRole json.RawMessage `json:"available_actions_by_role"`
}

// wholeInt — поле int у pydantic: 3.0 тоже 3.
type wholeInt int

func (n *wholeInt) UnmarshalJSON(raw []byte) error {
	var f float64
	if err := json.Unmarshal(raw, &f); err != nil || f != math.Trunc(f) {
		return fmt.Errorf("не целое: %s", raw)
	}
	*n = wholeInt(f)
	return nil
}

// orderedUUIDs — Dict[str, UUID] в порядке ключей, как у Python.
type orderedUUIDs []struct {
	key string
	id  uuid.UUID
}

func (o *orderedUUIDs) UnmarshalJSON(raw []byte) error {
	text := string(raw)
	pairs := parseOrdered(&text)
	*o = nil
	for _, p := range pairs {
		var id uuid.UUID
		if err := json.Unmarshal(p.val, &id); err != nil {
			return err
		}
		*o = append(*o, struct {
			key string
			id  uuid.UUID
		}{p.key, id})
	}
	return nil
}

func (o orderedUUIDs) MarshalJSON() ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteByte('{')
	for i, p := range o {
		if i > 0 {
			buf.WriteByte(',')
		}
		k, _ := json.Marshal(p.key)
		buf.Write(k)
		buf.WriteByte(':')
		v, _ := json.Marshal(p.id)
		buf.Write(v)
	}
	buf.WriteByte('}')
	return buf.Bytes(), nil
}

func (o orderedUUIDs) get(key string) *uuid.UUID {
	for _, p := range o {
		if p.key == key {
			id := p.id
			return &id
		}
	}
	return nil
}

func (o orderedUUIDs) set(key string, id uuid.UUID) orderedUUIDs {
	for i, p := range o {
		if p.key == key {
			o[i].id = id
			return o
		}
	}
	return append(o, struct {
		key string
		id  uuid.UUID
	}{key, id})
}

func (o orderedUUIDs) drop(key string) orderedUUIDs {
	out := o[:0]
	for _, p := range o {
		if p.key != key {
			out = append(out, p)
		}
	}
	return out
}

func newSide() *sceneSide {
	return &sceneSide{NpcIDs: []uuid.UUID{}, ItemIDs: []uuid.UUID{}, ObstacleIDs: []uuid.UUID{}, Obstacles: []json.RawMessage{}}
}

// obstacleID — id препятствия внутри стороны сцены.
func obstacleID(raw json.RawMessage) *uuid.UUID {
	var ob struct {
		ID any `json:"id"`
	}
	if json.Unmarshal(raw, &ob) != nil {
		return nil
	}
	return uidOf(ob.ID)
}

// normalizeObstacle — ObstacleOut.model_validate(...).model_dump(mode="json"): поля по порядку,
// лишние уходят.
func normalizeObstacle(raw json.RawMessage) (json.RawMessage, error) {
	var in struct {
		Name                  *string         `json:"name"`
		Tags                  *[]string       `json:"tags"`
		DescriptionForMaster  *string         `json:"description_for_master"`
		DescriptionForPlayers *string         `json:"description_for_players"`
		Data                  json.RawMessage `json:"data"`
		ID                    *uuid.UUID      `json:"id"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, err
	}
	if in.Name == nil || in.ID == nil {
		return nil, fmt.Errorf("препятствие без имени или id: %s", raw)
	}
	if len(in.Data) == 0 || isNull(in.Data) {
		in.Data = json.RawMessage("{}")
	}
	return json.Marshal(struct {
		Name                  string          `json:"name"`
		Tags                  *[]string       `json:"tags"`
		DescriptionForMaster  *string         `json:"description_for_master"`
		DescriptionForPlayers *string         `json:"description_for_players"`
		Data                  json.RawMessage `json:"data"`
		ID                    uuid.UUID       `json:"id"`
	}{*in.Name, in.Tags, in.DescriptionForMaster, in.DescriptionForPlayers, in.Data, *in.ID})
}

// parseSide — SceneElementsInner с _fill_obstacle_ids.
func parseSide(raw json.RawMessage) (*sceneSide, error) {
	side := newSide()
	if len(raw) == 0 || isNull(raw) {
		return side, nil
	}
	var in struct {
		NpcIDs      []uuid.UUID       `json:"npc_ids"`
		ItemIDs     []uuid.UUID       `json:"item_ids"`
		ObstacleIDs []uuid.UUID       `json:"obstacle_ids"`
		Obstacles   []json.RawMessage `json:"obstacles"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, err
	}
	if in.NpcIDs != nil {
		side.NpcIDs = in.NpcIDs
	}
	if in.ItemIDs != nil {
		side.ItemIDs = in.ItemIDs
	}
	for _, ob := range in.Obstacles {
		norm, err := normalizeObstacle(ob)
		if err != nil {
			return nil, err
		}
		side.Obstacles = append(side.Obstacles, norm)
	}
	if len(in.ObstacleIDs) > 0 {
		side.ObstacleIDs = in.ObstacleIDs
	} else {
		for _, ob := range side.Obstacles {
			if id := obstacleID(ob); id != nil {
				side.ObstacleIDs = append(side.ObstacleIDs, *id)
			}
		}
	}
	return side, nil
}

// parseScene — SceneInner.model_validate тела строки или документа, с _default_row_flags.
func parseScene(raw []byte) (*sceneInner, error) {
	var in map[string]json.RawMessage
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, err
	}
	sc := &sceneInner{Data: json.RawMessage("{}"), CharacterIDs: []uuid.UUID{}, Containers: []*sceneBucket{},
		Canvases: []*sceneCanvas{}, PlayerCanvas: orderedUUIDs{}, AvailableActionsByRole: json.RawMessage("{}")}
	str := func(key string, out any) error {
		if v, ok := in[key]; ok && !isNull(v) {
			return json.Unmarshal(v, out)
		}
		return nil
	}
	if err := str("id", &sc.ID); err != nil {
		return nil, err
	}
	if err := str("name", &sc.Name); err != nil {
		return nil, err
	}
	if v, ok := in["data"]; ok && !isNull(v) {
		sc.Data = v
	}
	if err := str("location_id", &sc.LocationID); err != nil {
		return nil, err
	}
	if err := str("character_ids", &sc.CharacterIDs); err != nil {
		return nil, err
	}
	if sc.CharacterIDs == nil {
		sc.CharacterIDs = []uuid.UUID{}
	}
	var err error
	if sc.Public, err = parseSide(in["public"]); err != nil {
		return nil, err
	}
	if sc.Private, err = parseSide(in["private"]); err != nil {
		return nil, err
	}
	var buckets []map[string]json.RawMessage
	if err := str("containers", &buckets); err != nil {
		return nil, err
	}
	if len(buckets) == 0 && sc.LocationID != uuid.Nil {
		// Старые сцены без контейнеров: корень — единственный контейнер.
		chars, _ := json.Marshal(sc.CharacterIDs)
		buckets = []map[string]json.RawMessage{{"location_id": in["location_id"], "character_ids": chars,
			"public": in["public"], "private": in["private"]}}
	}
	for _, b := range buckets {
		bucket := &sceneBucket{CharacterIDs: []uuid.UUID{}}
		if err := json.Unmarshal(b["location_id"], &bucket.LocationID); err != nil {
			return nil, err
		}
		if v, ok := b["character_ids"]; ok && !isNull(v) {
			if err := json.Unmarshal(v, &bucket.CharacterIDs); err != nil {
				return nil, err
			}
		}
		if bucket.Public, err = parseSide(b["public"]); err != nil {
			return nil, err
		}
		if bucket.Private, err = parseSide(b["private"]); err != nil {
			return nil, err
		}
		sc.Containers = append(sc.Containers, bucket)
	}
	var canvases []map[string]json.RawMessage
	if err := str("canvases", &canvases); err != nil {
		return nil, err
	}
	for _, c := range canvases {
		cv := &sceneCanvas{Tokens: []sceneToken{}, MaskIDs: []uuid.UUID{}}
		if err := json.Unmarshal(c["id"], &cv.ID); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(c["location_id"], &cv.LocationID); err != nil {
			return nil, err
		}
		if v, ok := c["name"]; ok {
			if err := json.Unmarshal(v, &cv.Name); err != nil {
				return nil, err
			}
		}
		if v, ok := c["grid_on"]; ok {
			if err := json.Unmarshal(v, &cv.GridOn); err != nil {
				return nil, err
			}
		}
		if v, ok := c["mask_ids"]; ok && !isNull(v) {
			if err := json.Unmarshal(v, &cv.MaskIDs); err != nil {
				return nil, err
			}
		}
		var tokens []map[string]json.RawMessage
		if v, ok := c["tokens"]; ok && !isNull(v) {
			if err := json.Unmarshal(v, &tokens); err != nil {
				return nil, err
			}
		}
		for _, t := range tokens {
			tk, err := parseToken(t)
			if err != nil {
				return nil, err
			}
			cv.Tokens = append(cv.Tokens, tk)
		}
		sc.Canvases = append(sc.Canvases, cv)
	}
	if err := str("shown_canvas_id", &sc.ShownCanvasID); err != nil {
		return nil, err
	}
	if v, ok := in["player_canvas"]; ok && !isNull(v) {
		if err := json.Unmarshal(v, &sc.PlayerCanvas); err != nil {
			return nil, err
		}
	}
	if err := str("parent_scene_id", &sc.ParentSceneID); err != nil {
		return nil, err
	}
	if err := str("expanded", &sc.Expanded); err != nil {
		return nil, err
	}
	if v, ok := in["in_top_row"]; ok {
		if err := json.Unmarshal(v, &sc.InTopRow); err != nil {
			return nil, err
		}
	} else {
		sc.InTopRow = sc.ParentSceneID == nil
	}
	for key, out := range map[string]*bool{"show_parent_scene_map": &sc.ShowParentSceneMap, "merge_subscenes": &sc.MergeSubscenes} {
		if err := str(key, out); err != nil {
			return nil, err
		}
	}
	if err := str("sublocation_of_scene_id", &sc.SublocationOfSceneID); err != nil {
		return nil, err
	}
	if err := str("datetime", &sc.Datetime); err != nil {
		return nil, err
	}
	if v, ok := in["available_actions_by_role"]; ok && !isNull(v) {
		sc.AvailableActionsByRole = v
	}
	return sc, nil
}

func parseToken(t map[string]json.RawMessage) (sceneToken, error) {
	tk := sceneToken{SpanW: 1, SpanH: 1}
	if err := json.Unmarshal(t["entity_type"], &tk.EntityType); err != nil {
		return tk, err
	}
	if err := json.Unmarshal(t["entity_id"], &tk.EntityID); err != nil {
		return tk, err
	}
	for key, out := range map[string]*wholeInt{"col": &tk.Col, "row": &tk.Row, "span_w": &tk.SpanW, "span_h": &tk.SpanH} {
		if v, ok := t[key]; ok {
			if err := json.Unmarshal(v, out); err != nil {
				return tk, err
			}
		}
	}
	for key, out := range map[string]**pyFloat{"x": &tk.X, "y": &tk.Y} {
		if v, ok := t[key]; ok && !isNull(v) {
			var f float64
			if err := json.Unmarshal(v, &f); err != nil {
				return tk, err
			}
			p := pyFloat(f)
			*out = &p
		}
	}
	return tk, nil
}

// syncProjection — sync_scene_projection: корень сцены зеркалит свои списки, character_ids —
// объединение всех локаций дерева.
func (sc *sceneInner) syncProjection() {
	if len(sc.Containers) == 0 {
		sc.Containers = []*sceneBucket{{LocationID: sc.LocationID,
			CharacterIDs: append([]uuid.UUID{}, sc.CharacterIDs...), Public: sc.Public, Private: sc.Private}}
	}
	var root *sceneBucket
	for _, b := range sc.Containers {
		if b.LocationID == sc.LocationID {
			root = b
			break
		}
	}
	if root == nil {
		root = &sceneBucket{LocationID: sc.LocationID, CharacterIDs: []uuid.UUID{}, Public: sc.Public, Private: sc.Private}
		sc.Containers = append([]*sceneBucket{root}, sc.Containers...)
	} else {
		root.Public, root.Private = sc.Public, sc.Private
		known := map[uuid.UUID]bool{}
		for _, b := range sc.Containers {
			for _, c := range b.CharacterIDs {
				known[c] = true
			}
		}
		for _, c := range sc.CharacterIDs {
			if !known[c] {
				root.CharacterIDs = append(root.CharacterIDs, c)
				known[c] = true
			}
		}
	}
	union := []uuid.UUID{}
	seen := map[uuid.UUID]bool{}
	for _, b := range sc.Containers {
		for _, c := range b.CharacterIDs {
			if !seen[c] {
				seen[c] = true
				union = append(union, c)
			}
		}
	}
	sc.CharacterIDs = union
}

// removeCharacter — remove_scene_character: из всех контейнеров и из корня.
func (sc *sceneInner) removeCharacter(id uuid.UUID) bool {
	changed := false
	for _, b := range sc.Containers {
		kept := withoutID(b.CharacterIDs, id)
		if len(kept) != len(b.CharacterIDs) {
			b.CharacterIDs, changed = kept, true
		}
	}
	kept := withoutID(sc.CharacterIDs, id)
	if len(kept) != len(sc.CharacterIDs) {
		sc.CharacterIDs, changed = kept, true
	}
	return changed
}

// switchRoot — switch_scene_root: прежняя локация сохраняет свои списки, новая получает свой контейнер.
func (sc *sceneInner) switchRoot(location uuid.UUID, private *sceneSide) {
	sc.syncProjection()
	sc.LocationID = location
	var bucket *sceneBucket
	for _, b := range sc.Containers {
		if b.LocationID == location {
			bucket = b
			break
		}
	}
	if bucket == nil {
		if private == nil {
			private = newSide()
		}
		bucket = &sceneBucket{LocationID: location, CharacterIDs: []uuid.UUID{}, Public: newSide(), Private: private}
		sc.Containers = append(sc.Containers, bucket)
	}
	sc.Public, sc.Private = bucket.Public, bucket.Private
	sc.syncProjection()
}

func withoutID(list []uuid.UUID, id uuid.UUID) []uuid.UUID {
	out := []uuid.UUID{}
	for _, x := range list {
		if x != id {
			out = append(out, x)
		}
	}
	return out
}

// sceneBody — тело строки session_scene: dump сцены, obstacle_ids из препятствий и _position.
func sceneBody(sc *sceneInner, position int) (ordered, error) {
	raw, err := json.Marshal(sc)
	if err != nil {
		return nil, err
	}
	text := string(raw)
	body := parseOrdered(&text)
	for _, key := range []string{"public", "private"} {
		side := ordered{}
		if v := bytes.TrimSpace(body.get(key)); len(v) > 0 && v[0] == '{' {
			t := string(v)
			side = parseOrdered(&t)
		}
		// normalize_scene_body: obstacle_ids пусты — берём из препятствий.
		var ids []any
		_ = decodeNumbers(side.get("obstacle_ids"), &ids)
		if len(ids) == 0 {
			var obstacles []any
			_ = decodeNumbers(side.get("obstacles"), &obstacles)
			list := []string{}
			for _, ob := range obstacles {
				if id := asMap(ob)["id"]; truthy(id) {
					list = append(list, fmt.Sprint(id))
				}
			}
			side = side.set("obstacle_ids", list)
		}
		sideText, _ := json.Marshal(side)
		body = body.with(key, sideText)
	}
	return body.set("_position", position), nil
}

// sameJSON — сравнение тел, как у Python: словари без порядка ключей, 1 == 1.0.
func sameJSON(a, b any) bool {
	norm := func(v any) any {
		raw, _ := json.Marshal(v)
		var out any
		_ = json.Unmarshal(raw, &out)
		return out
	}
	return reflect.DeepEqual(norm(a), norm(b))
}

// sceneRows — сцены стола из session_scene, по порядку, как SessionObjectStore.load.
func (s *Server) sceneRows(ctx context.Context, q querier, session uuid.UUID) ([]*sceneInner, error) {
	rows, err := q.Query(ctx, `SELECT body::text FROM session_scene WHERE session_id = $1
		ORDER BY coalesce((body->>'_position')::int, 0), ctid`, session)
	if err != nil {
		return nil, err
	}
	texts, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	out := make([]*sceneInner, 0, len(texts))
	for _, t := range texts {
		sc, err := parseScene([]byte(t))
		if err != nil {
			return nil, fmt.Errorf("сцена стола %s: %w", session, err)
		}
		out = append(out, sc)
	}
	return out, nil
}

// saveScenes — _save_scenes: проекция каждой сцены и запись, как SessionObjectStore.save.
func saveScenes(ctx context.Context, tx pgx.Tx, session uuid.UUID, scenes []*sceneInner) error {
	bodies := make([]ordered, 0, len(scenes))
	for i, sc := range scenes {
		sc.syncProjection()
		body, err := sceneBody(sc, i)
		if err != nil {
			return err
		}
		bodies = append(bodies, body)
	}
	return saveRows(ctx, tx, "session_scene", "scene", session, bodies)
}

// sessionTables — таблицы рабочего состояния стола (SessionObjectStore._KIND).
var sessionTables = map[string]bool{"session_scene": true, "session_action": true, "session_map_overlay": true}

// saveRows — SessionObjectStore.save для сцен, ходов и рисунков: новые строки, изменённые тела
// (сравнение как у Python — словари без порядка ключей) и gone для пропавших. Тела уже с _position.
func saveRows(ctx context.Context, tx pgx.Tx, table, objectType string, session uuid.UUID, bodies []ordered) error {
	if !sessionTables[table] {
		return fmt.Errorf("не таблица стола: %s", table)
	}
	type row struct {
		body    any
		version int
	}
	rows, err := tx.Query(ctx, `SELECT id, body::text, version FROM `+table+` WHERE session_id = $1 ORDER BY ctid FOR UPDATE`, session)
	if err != nil {
		return err
	}
	existing := map[uuid.UUID]row{}
	var order []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		var text string
		var version int
		if err := rows.Scan(&id, &text, &version); err != nil {
			rows.Close()
			return err
		}
		var body any
		_ = json.Unmarshal([]byte(text), &body)
		existing[id] = row{body, version}
		order = append(order, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	kept := map[uuid.UUID]bool{}
	for _, body := range bodies {
		id, ok := body.rowID("id")
		if !ok {
			continue
		}
		kept[id] = true
		text, err := json.Marshal(body)
		if err != nil {
			return err
		}
		old, ok := existing[id]
		switch {
		case !ok:
			_, err = tx.Exec(ctx, `INSERT INTO `+table+` (id, session_id, body) VALUES ($1, $2, $3::text::json)`,
				id, session, string(text))
		case !sameJSON(old.body, json.RawMessage(text)):
			_, err = tx.Exec(ctx, `UPDATE `+table+` SET body = $2::text::json WHERE id = $1`, id, string(text))
		}
		if err != nil {
			return err
		}
	}
	for _, id := range order {
		if kept[id] {
			continue
		}
		if _, err := tx.Exec(ctx, `INSERT INTO object_change (object_type, object_id, version, op, session_id, changed_at)
			VALUES ($1, $2, $3, 'gone', $4, now())`, objectType, id, max(existing[id].version, 1), session); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM `+table+` WHERE id = $1`, id); err != nil {
			return err
		}
	}
	return nil
}
