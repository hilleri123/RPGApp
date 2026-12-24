package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Операции, которыми правила меняют игру (app/rules/operations.py): данные и теги объектов,
// сцен и препятствий, строка летописи. Всё — одной транзакцией вместе с ходом.
//
// Предметы и деньги — sessionturnitems.go. Всё, что Python разобрал бы с исключением (KeyError,
// TypeError), Go отдаёт ему: их текст Go не повторит.

// opRefusal — OperationError: ход отклоняется с этим текстом, игра не меняется.
type opRefusal struct{ msg string }

func (e opRefusal) Error() string { return e.msg }

func refuseOp(format string, args ...any) error { return opRefusal{fmt.Sprintf(format, args...)} }

// keyMissing — KeyError в обработчике операции: Operations.apply пишет его в отказ хода.
func keyMissing(op, key string) error {
	return refuseOp("Операция %s описана неверно: KeyError(%s)", op, pyStrRepr(key))
}

// turnOp — операция, разобранная заранее: всё, что можно проверить без базы.
type turnOp struct {
	name  string
	kind  string
	id    uuid.UUID
	path  []string
	value *otree      // data.set
	by    json.Number // data.add
	tags  []string
	line  *chronicleOp
	bad   error // отказ, который Python дал бы на этой операции (после прежних)

	qty              *int       // item.move, item.remove
	qtyText          string     // item.remove: как количество напишет f-строка Python
	to               *opTarget  // item.move, item.add
	item             *newItemOp // item.add
	currency, reason string     // money.add
	amount           int
}

type chronicleOp struct {
	kind, text  string
	subjectKind *string
	subject     *uuid.UUID
	payload     *otree
}

var opHandlers = map[string]bool{"data.set": true, "data.add": true, "data.unset": true, "tags.add": true,
	"tags.remove": true, "tags.set": true, "item.move": true, "item.remove": true, "item.add": true,
	"money.add": true, "chronicle.add": true}

// planOps разбирает операции. false — шаг ведёт Python.
func planOps(list []json.RawMessage) ([]turnOp, bool) {
	out := make([]turnOp, 0, len(list))
	for _, raw := range list {
		t, err := parseTree(raw)
		if err != nil || !t.isObject() {
			return nil, false
		}
		var op turnOp
		name := t.get("op")
		switch {
		case name == nil || name.isNull():
			op.bad = refuseOp("Неизвестная операция None")
		default:
			s, ok := strictString(name.raw)
			if !ok {
				return nil, false
			}
			op.name = s
			if !opHandlers[s] {
				op.bad = refuseOp("Неизвестная операция %s", s)
			}
		}
		if op.bad != nil {
			out = append(out, op)
			// Дальше Python не идёт: операция отклоняет ход.
			return out, true
		}
		switch op.name {
		case "item.move", "item.remove", "item.add", "money.add":
			stop, ok := planItemOp(&op, t)
			if !ok {
				return nil, false
			}
			out = append(out, op)
			if stop || op.bad != nil {
				return out, true
			}
			continue
		case "chronicle.add":
			if t.get("line") == nil {
				op.bad = keyMissing(op.name, "line")
				out = append(out, op)
				return out, true
			}
			line, ok := planChronicle(t.get("line"))
			if !ok {
				return nil, false
			}
			op.line = line
			out = append(out, op)
			continue
		}
		// data.* — сначала путь и значение, потом объект; tags.* — сначала вид, потом теги.
		if strings.HasPrefix(op.name, "data.") {
			path := t.get("path")
			if path == nil {
				op.bad = keyMissing(op.name, "path")
			} else if path.kind != '[' || len(path.arr) == 0 {
				op.bad = refuseOp("Не указано поле в data")
			} else {
				for _, p := range path.arr {
					s, ok := strictString(p.raw)
					if p.kind != 0 || !ok || s == "" {
						op.bad = refuseOp("Не указано поле в data")
						break
					}
					op.path = append(op.path, s)
				}
			}
			if op.bad == nil {
				switch op.name {
				case "data.set":
					if op.value = t.get("value"); op.value == nil {
						op.bad = keyMissing(op.name, "value")
					}
				case "data.add":
					by := t.get("by")
					if by == nil {
						op.bad = keyMissing(op.name, "by")
					} else if by.kind != 0 || !isNumberText(by.raw) {
						return nil, false // не число: True прибавится как 1, строка упадёт TypeError — пусть решает Python
					} else {
						op.by = json.Number(by.raw)
					}
				}
			}
		}
		if op.bad == nil {
			kind := t.get("kind")
			if kind == nil {
				op.bad = keyMissing(op.name, "kind")
			} else if k, ok := strictString(kind.raw); !ok {
				return nil, false
			} else {
				op.kind = k
			}
			if op.bad == nil && strings.HasPrefix(op.name, "tags.") {
				if op.kind == "scene" || op.kind == "container" {
					op.bad = refuseOp("У сцен и контейнеров тегов нет")
				} else if tags := t.get("tags"); tags == nil {
					op.bad = keyMissing(op.name, "tags")
				} else {
					if tags.kind != '[' {
						return nil, false
					}
					op.tags = []string{}
					for _, tag := range tags.arr {
						s, ok := strictString(tag.raw)
						if tag.kind != 0 || !ok {
							return nil, false // str(tag) у Python Go не повторит
						}
						op.tags = append(op.tags, s)
					}
				}
			}
		}
		if op.bad == nil {
			idNode := t.get("id")
			id, ok := uuid.Nil, false
			if idNode != nil {
				id, ok = opUUID(idNode)
			}
			if idNode == nil {
				op.bad = keyMissing(op.name, "id")
			} else if !ok {
				if s, isStr := strictString(idNode.raw); isStr && idNode.kind == 0 {
					op.bad = refuseOp("Неверный id %s", s)
				} else if idNode.isNull() {
					op.bad = refuseOp("Неверный id None")
				} else {
					return nil, false
				}
			}
			op.id = id
		}
		if op.bad == nil && op.kind != "scene" && op.kind != "obstacle" && !slices.Contains(
			[]string{"character", "npc", "item", "container"}, op.kind) {
			op.bad = refuseOp("Неизвестный вид объекта %s", op.kind)
		}
		out = append(out, op)
		if op.bad != nil {
			return out, true
		}
	}
	return out, true
}

// isNumberText — само число JSON, не строка с числом: "5" Python к числу не прибавит.
func isNumberText(raw json.RawMessage) bool {
	var n json.Number
	return len(raw) > 0 && (raw[0] == '-' || raw[0] >= '0' && raw[0] <= '9') && decodeNumbers(raw, &n) == nil
}

func isIntText(raw json.RawMessage) bool {
	s := string(bytes.TrimSpace(raw))
	_, ok := new(big.Int).SetString(s, 10)
	return ok
}

// opUUID — _uuid: UUID(str(value)).
func opUUID(t *otree) (uuid.UUID, bool) {
	if t.kind != 0 {
		return uuid.Nil, false
	}
	return pyUUIDText(t.raw)
}

func planChronicle(line *otree) (*chronicleOp, bool) {
	if !line.isObject() {
		return nil, false
	}
	kind := line.get("kind")
	if kind == nil {
		return nil, false
	}
	k, ok := strictString(kind.raw)
	if !ok || kind.kind != 0 {
		return nil, false
	}
	c := &chronicleOp{kind: k, payload: emptyObject()}
	if t := line.get("text"); t != nil && truthy(t.value()) {
		s, ok := strictString(t.raw)
		if !ok || t.kind != 0 {
			return nil, false
		}
		c.text = s
	}
	if t := line.get("subject_kind"); t != nil && !t.isNull() {
		s, ok := strictString(t.raw)
		if !ok || t.kind != 0 {
			return nil, false
		}
		c.subjectKind = &s
	}
	if t := line.get("subject_id"); t != nil && !t.isNull() {
		s, ok := strictString(t.raw)
		if !ok || t.kind != 0 {
			return nil, false
		}
		// Текст летописи Python пишет id как прислали: Go берётся только за обычную запись.
		id, err := uuid.Parse(s)
		if err != nil || id.String() != s {
			return nil, false
		}
		c.subject = &id
	}
	if t := line.get("payload"); t != nil && truthy(t.value()) {
		if !t.isObject() {
			return nil, false
		}
		c.payload = t
	}
	return c, true
}

// turnOps — Operations: одна транзакция, игра этого стола.
type turnOps struct {
	s     *Server
	w     *liveWorld
	tx    pgx.Tx
	user  uuid.UUID
	stamp chronicleStamp
	gone  []uuid.UUID // gone_from_scenes: предметы, которым больше не место в сценах
}

func (o *turnOps) apply(ctx context.Context, ops []turnOp) error {
	for _, op := range ops {
		if op.bad != nil {
			return op.bad
		}
		var err error
		switch {
		case op.name == "chronicle.add":
			err = o.chronicle(ctx, op.line)
		case op.name == "item.move":
			err = o.moveOp(ctx, op)
		case op.name == "item.remove":
			err = o.removeOp(ctx, op)
		case op.name == "item.add":
			err = o.addOp(ctx, op)
		case op.name == "money.add":
			err = o.moneyOp(ctx, op)
		case op.kind == "scene" || op.kind == "obstacle":
			err = o.changeScenes(ctx, op)
		default:
			err = o.changeRow(ctx, op)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// change — правка data и тегов одного объекта, как change(body) у Python.
func (op turnOp) change(data, tags *otree) error {
	switch op.name {
	case "data.set":
		holder, err := dataParent(data, op.path, true)
		if err != nil {
			return err
		}
		holder.set(op.path[len(op.path)-1], op.value)
	case "data.add":
		holder, err := dataParent(data, op.path, true)
		if err != nil {
			return err
		}
		last := op.path[len(op.path)-1]
		old := holder.get(last)
		// old + by как у Python: два целых — целое любой длины, а с дробью — float.
		sum, oldFloat := new(big.Int), (*float64)(nil)
		if old != nil && truthy(old.value()) { // holder.get(...) or 0
			if old.kind != 0 || bytes.Equal(old.raw, []byte("true")) {
				return refuseOp("В поле %s не число", strings.Join(op.path, "."))
			}
			if _, ok := sum.SetString(string(old.raw), 10); !ok {
				var n json.Number
				if decodeNumbers(old.raw, &n) != nil {
					return refuseOp("В поле %s не число", strings.Join(op.path, "."))
				}
				f, err := strconv.ParseFloat(n.String(), 64)
				if err != nil {
					return errHandOff // за пределами float: json у Python прочёл бы inf
				}
				oldFloat = &f
			}
		}
		by, byInt := new(big.Int).SetString(op.by.String(), 10)
		if oldFloat == nil && byInt {
			holder.set(last, &otree{raw: json.RawMessage(sum.Add(sum, by).String())})
			break
		}
		a, b := 0.0, 0.0
		if oldFloat != nil {
			a = *oldFloat
		} else if a, _ = new(big.Float).SetInt(sum).Float64(); math.IsInf(a, 0) {
			return errHandOff // OverflowError у Python
		}
		if byInt {
			if b, _ = new(big.Float).SetInt(by).Float64(); math.IsInf(b, 0) {
				return errHandOff
			}
		} else if f, err := strconv.ParseFloat(op.by.String(), 64); err != nil {
			return errHandOff
		} else {
			b = f
		}
		total := a + b
		if math.IsInf(total, 0) || math.IsNaN(total) {
			return errHandOff // json.dumps записал бы Infinity
		}
		holder.set(last, &otree{raw: json.RawMessage(pyFloatRepr(total))})
	case "data.unset":
		holder, err := dataParent(data, op.path, false)
		if err != nil {
			return err
		}
		if holder != nil {
			holder.pop(op.path[len(op.path)-1])
		}
	case "tags.add", "tags.remove", "tags.set":
		have := treeStrings(tags)
		var next []string
		switch op.name {
		case "tags.add":
			next = uniqueStrings(append(slices.Clone(have), op.tags...))
		case "tags.remove":
			for _, t := range have {
				if !slices.Contains(op.tags, t) {
					next = append(next, t)
				}
			}
		case "tags.set":
			next = uniqueStrings(op.tags)
		}
		fresh, _ := treeValue(orEmptyStrings(next))
		*tags = *fresh
	}
	return nil
}

func orEmptyStrings(v []string) []string {
	if v == nil {
		return []string{}
	}
	return v
}

func uniqueStrings(list []string) []string {
	out := []string{}
	for _, s := range list {
		if !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}

// treeStrings — теги объекта; не строки Python оставил бы как есть, их Go не трогает.
func treeStrings(t *otree) []string {
	out := []string{}
	if t == nil || t.kind != '[' {
		return out
	}
	for _, v := range t.arr {
		if s, ok := strictString(v.raw); ok && v.kind == 0 {
			out = append(out, s)
		}
	}
	return out
}

// dataParent — _parent: словарь, в котором лежит последнее поле пути.
func dataParent(data *otree, path []string, create bool) (*otree, error) {
	node := data
	for depth, key := range path[:len(path)-1] {
		child := node.get(key)
		if child.isNull() {
			if !create {
				return nil, nil
			}
			child = emptyObject()
			node.set(key, child)
		}
		node = child
		if !node.isObject() {
			return nil, refuseOp("Поле %s — не объект", strings.Join(path[:depth+1], "."))
		}
	}
	return node, nil
}

var opTables = map[string]string{"character": "player_character", "npc": "npc", "item": "game_item", "container": "inventory"}

// changeRow — _change для персонажа, НПС, предмета и контейнера.
func (o *turnOps) changeRow(ctx context.Context, op turnOp) error {
	table := opTables[op.kind]
	cols := "data::text, tags::text, scenario_id"
	switch op.kind {
	case "character":
		cols = "data::text, tags::text, NULL::uuid"
	case "container":
		cols = "data::text, NULL::text, scenario_id"
	}
	var dataText, tagsText *string
	var scenario *uuid.UUID
	err := o.tx.QueryRow(ctx, `SELECT `+cols+` FROM `+table+` WHERE id = $1 FOR UPDATE`, op.id).
		Scan(&dataText, &tagsText, &scenario)
	missing := refuseOp("Объекта %s %s нет в этой игре", op.kind, op.id)
	if errors.Is(err, pgx.ErrNoRows) {
		return missing
	}
	if err != nil {
		return err
	}
	ours, err := o.ours(ctx, op.kind, op.id, scenario)
	if err != nil {
		return err
	}
	if !ours {
		return missing
	}
	data := emptyObject()
	if dataText != nil {
		if t, err := parseTree([]byte(*dataText)); err == nil && truthy(t.value()) {
			data = t
		}
	}
	if !data.isObject() {
		return errHandOff
	}
	tags := &otree{kind: '[', arr: []*otree{}}
	if tagsText != nil {
		if t, err := parseTree([]byte(*tagsText)); err == nil && t.kind == '[' {
			tags = t
		}
	}
	before := treeStrings(tags)
	if err := op.change(data, tags); err != nil {
		return err
	}
	dataRaw, _ := data.MarshalJSON()
	if op.kind == "container" {
		if _, err := o.tx.Exec(ctx, `UPDATE inventory SET data = $1::text::json WHERE id = $2`, string(dataRaw), op.id); err != nil {
			return err
		}
		if scenario != nil {
			return TouchEdited(ctx, o.tx, *scenario)
		}
		return nil
	}
	tagsRaw, _ := tags.MarshalJSON()
	if _, err := o.tx.Exec(ctx, `UPDATE `+table+` SET data = $1::text::json, tags = $2::text::json WHERE id = $3`,
		string(dataRaw), string(tagsRaw), op.id); err != nil {
		return err
	}
	// Хуки записи: фронты по тегам (НПС и предметы) и отметка правки заготовки.
	if op.kind == "character" {
		var linked []uuid.UUID
		rows, err := o.tx.Query(ctx, `SELECT scenario_id FROM character_scenario WHERE character_id = $1`, op.id)
		if err != nil {
			return err
		}
		if linked, err = pgx.CollectRows(rows, pgx.RowTo[uuid.UUID]); err != nil {
			return err
		}
		return TouchEdited(ctx, o.tx, linked...)
	}
	if scenario != nil {
		front := FrontNPC
		if op.kind == "item" {
			front = FrontItem
		}
		if err := FrontTags(ctx, o.tx, *scenario, front, op.id, before, treeStrings(tags)); err != nil {
			return err
		}
		return TouchEdited(ctx, o.tx, *scenario)
	}
	return nil
}

// ours — _is_ours: объект этой игры. Чужой для правил не существует.
func (o *turnOps) ours(ctx context.Context, kind string, id uuid.UUID, scenario *uuid.UUID) (bool, error) {
	if kind != "character" && scenario != nil && *scenario == o.w.scenario {
		return true, nil
	}
	var owner *uuid.UUID
	switch kind {
	case "character":
		owner = &id
	case "container":
		if err := o.tx.QueryRow(ctx, `SELECT character_id FROM inventory WHERE id = $1`, id).Scan(&owner); err != nil {
			return false, err
		}
	case "item":
		// Герой приносит вещи из прошлых игр: они числятся за другим сценарием.
		err := o.tx.QueryRow(ctx, `SELECT i.character_id FROM inventory i JOIN inventory_item ii ON ii.inventory_id = i.id
			WHERE ii.item_id = $1 LIMIT 1`, id).Scan(&owner)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return false, err
		}
	default:
		return false, nil
	}
	if owner == nil {
		return false, nil
	}
	err := member(ctx, o.tx, o.w.scenario, *owner)
	if errors.Is(err, notInScenarioCharacter) {
		return false, nil
	}
	return err == nil, err
}

// changeScenes — _change_scenes: сцена и её препятствия лежат одним документом, препятствие —
// сразу в нескольких его местах. Строки пишутся как есть, без пересборки сцены.
func (o *turnOps) changeScenes(ctx context.Context, op turnOp) error {
	rows, err := o.tx.Query(ctx, `SELECT id, body::text FROM session_scene WHERE session_id = $1 FOR UPDATE`, o.w.session)
	if err != nil {
		return err
	}
	type sceneRow struct {
		id   uuid.UUID
		body string
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (sceneRow, error) {
		var s sceneRow
		return s, r.Scan(&s.id, &s.body)
	})
	if err != nil {
		return err
	}
	want := op.id.String()
	found := false
	for _, row := range list {
		body, err := parseTree([]byte(row.body))
		if err != nil || !body.isObject() {
			return errHandOff
		}
		var targets []*otree
		if op.kind == "scene" {
			if id := body.get("id"); id != nil && treeText(id) == want {
				targets = append(targets, body)
			}
		} else {
			holders := []*otree{body}
			if c := body.get("containers"); c != nil && c.kind == '[' {
				holders = append(holders, c.arr...)
			}
			for _, holder := range holders {
				for _, side := range []string{"public", "private"} {
					obstacles := holder.get(side).get("obstacles")
					if obstacles == nil || obstacles.kind != '[' {
						continue
					}
					for _, ob := range obstacles.arr {
						if id := ob.get("id"); id != nil && treeText(id) == want {
							targets = append(targets, ob)
						}
					}
				}
			}
		}
		for _, target := range targets {
			data := target.get("data")
			if data == nil || !truthy(data.value()) {
				data = emptyObject()
				target.set("data", data)
			}
			tags := target.get("tags")
			if tags == nil || !truthy(tags.value()) {
				tags = &otree{kind: '[', arr: []*otree{}}
				target.set("tags", tags)
			}
			if !data.isObject() {
				return errHandOff
			}
			if err := op.change(data, tags); err != nil {
				return err
			}
			found = true
		}
		if len(targets) > 0 {
			raw, _ := body.MarshalJSON()
			if _, err := o.tx.Exec(ctx, `UPDATE session_scene SET body = $1::text::json WHERE id = $2 AND session_id = $3`,
				string(raw), row.id, o.w.session); err != nil {
				return err
			}
		}
	}
	if !found {
		return refuseOp("Объекта %s %s нет в этой игре", op.kind, want)
	}
	return nil
}

// treeText — str(value) для строки и числа, как сравнивает Python.
func treeText(t *otree) string {
	if s, ok := strictString(t.raw); ok {
		return s
	}
	return string(t.raw)
}

// chronicle — chronicle_add: строка летописи со штампом игры, текст собран по виду строки.
func (o *turnOps) chronicle(ctx context.Context, c *chronicleOp) error {
	payload, _ := c.payload.value().(map[string]any)
	text, err := renderChronicle(c.kind, c.text, c.subject, payload, o.stamp)
	if err != nil {
		return errHandOff // int() у Python упал бы с исключением
	}
	payloadRaw, _ := c.payload.MarshalJSON()
	_, err = o.tx.Exec(ctx, `INSERT INTO chronicle_line (id, scenario_id, kind, text, subject_kind, subject_id, real_at,
			game_time, scene_id, scene_time, location_id, payload, author_user_id)
		VALUES ($1, $2, $3, $4, $5, $6, now(), $7, $8, $9, $10, $11::text::json, $12)`,
		uuid.New(), o.w.scenario, c.kind, text, c.subjectKind, c.subject, o.stamp.gameTime, o.stamp.sceneID,
		o.stamp.sceneTime, o.stamp.locationID, string(payloadRaw), o.user)
	return err
}

// turnStamp — stamp_from_inner: время игры и сцена хода с её местом.
func (s *Server) turnStamp(ctx context.Context, w *liveWorld, scene uuid.UUID) (chronicleStamp, error) {
	var st chronicleStamp
	gameTime, err := s.sessionGameTime(ctx, w)
	if err != nil {
		return st, err
	}
	st.gameTime = gameTime
	scenes, err := s.sceneRows(ctx, s.DB, w.session)
	if err != nil {
		return st, err
	}
	for _, sc := range scenes {
		if sc.ID == scene {
			id, loc := sc.ID, sc.LocationID
			st.sceneID, st.sceneTime, st.locationID = &id, sc.Datetime, &loc
			if loc == uuid.Nil {
				st.locationID = nil
			}
			break
		}
	}
	return st, nil
}
