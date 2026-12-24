package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Объекты сценария в API мастера (services/scenario_objects.py): правка меняет только
// переданные поля, версия — отпечаток тела объекта.

// apiKind — вид объектов: таблица, поля и картинки.
type apiKind struct {
	name   string
	table  string
	rule   string   // сущность для правил; "" — правила не участвуют
	texts  []string // HTML-поля
	plain  []string // прочие поля, которые можно менять
	images []string
	todo   string   // вид объекта у комментария
	live   []string // что перечитать столу после правки
	folder string   // папка картинок
	front  string   // вид во фронте; "" — во фронт не входит
}

var apiKinds = []apiKind{
	{"locations", "location", "location", []string{"description_for_master", "description_for_players"},
		[]string{"parent_location_id", "is_start"}, []string{"icon", "map"}, "location",
		[]string{"locations", "scenes"}, "location", FrontLocation},
	{"npcs", "npc", "npc", []string{"description_for_master", "description_for_players"},
		nil, []string{"icon", "img"}, "npc", []string{"npcs"}, "npc", FrontNPC},
	{"items", "game_item", "item", []string{"description_for_master", "description_for_players"},
		[]string{"owner"}, []string{"icon", "img"}, "item", []string{"items"}, "item", FrontItem},
	{"characters", "player_character", "character", []string{"story"}, []string{"short_desc"},
		[]string{"icon", "img"}, "character", []string{"characters"}, "character", ""},
	{"notes", "note", "", []string{"text"}, []string{"parent_note_id", "sort_order"}, []string{"icon", "img"},
		"note", []string{"notes"}, "note", ""},
	{"expositions", "scene_exposure", "", nil, []string{"location_id", "order_num", "npc_ids", "item_ids"}, nil,
		"scene_exposure", []string{"locations"}, "", ""},
}

var apiKindNames = func() []string {
	out := make([]string, len(apiKinds))
	for i, k := range apiKinds {
		out[i] = k.name
	}
	return out
}()

func apiKindOf(name string) apiKind {
	for _, k := range apiKinds {
		if k.name == name {
			return k
		}
	}
	return apiKind{}
}

// scope — объект этого сценария; персонаж связан со сценарием отдельной строкой.
func (k apiKind) scope(arg string) string {
	if k.table == "player_character" {
		return `id IN (SELECT character_id FROM character_scenario WHERE scenario_id = ` + arg + `)`
	}
	return `scenario_id = ` + arg
}

func (k apiKind) writable() []string {
	out := []string{"name", "tags"}
	out = append(out, k.texts...)
	out = append(out, k.plain...)
	if k.rule != "" {
		out = append(out, "data")
	}
	slices.Sort(out)
	return out
}

// Ссылки полей на другие объекты сценария и связи заготовки сцены.
var (
	apiReferences = map[string]string{"parent_location_id": "locations", "location_id": "locations", "parent_note_id": "notes"}
	apiLinks      = []struct{ field, table, column, target string }{
		{"npc_ids", "scene_exposure_npc", "npc_id", "npcs"},
		{"item_ids", "scene_exposure_item", "item_id", "items"},
	}
)

func isAPILink(field string) bool { return field == "npc_ids" || field == "item_ids" }

var objectNotInScenario = failure{status: http.StatusNotFound, detail: "Объект не найден в этом сценарии"}

// ── чтение ────────────────────────────────────────────────────────────────────

// columns — колонки строки по порядку тела: id, имя, теги, тексты, прочие поля, data, картинки.
func (k apiKind) columns() string {
	cols := []string{"id", "name", "coalesce(tags::text, 'null')"}
	cols = append(cols, k.texts...)
	for _, f := range k.plain {
		if f != "owner" && !isAPILink(f) {
			cols = append(cols, f)
		}
	}
	if k.rule != "" {
		cols = append(cols, "coalesce(data::text, 'null')")
	}
	for _, slot := range k.images {
		cols = append(cols, slot+"_url")
	}
	return strings.Join(cols, ", ")
}

// apiRow — строка объекта в виде тела, без владельца, связей и версии.
type apiRow struct {
	id   uuid.UUID
	body ordered
}

func (k apiKind) scan(row pgx.Row) (apiRow, error) {
	var id uuid.UUID
	var name, tags string
	texts := make([]*string, len(k.texts))
	var plain []string
	for _, f := range k.plain {
		if f != "owner" && !isAPILink(f) {
			plain = append(plain, f)
		}
	}
	values := make([]any, len(plain))
	var data string
	images := make([]*string, len(k.images))
	dest := []any{&id, &name, &tags}
	for i := range texts {
		dest = append(dest, &texts[i])
	}
	for i := range values {
		dest = append(dest, &values[i])
	}
	if k.rule != "" {
		dest = append(dest, &data)
	}
	for i := range images {
		dest = append(dest, &images[i])
	}
	if err := row.Scan(dest...); err != nil {
		return apiRow{}, err
	}
	raw := func(v any) json.RawMessage { b, _ := json.Marshal(v); return b }
	tagList := json.RawMessage(tags)
	var list []any
	if json.Unmarshal(tagList, &list) != nil || list == nil { // list(row.tags or [])
		tagList = json.RawMessage("[]")
	}
	body := ordered{{"id", raw(id.String())}, {"kind", raw(k.name)}, {"name", raw(name)}, {"tags", tagList}}
	for i, f := range k.texts {
		body = append(body, kv{f, raw(texts[i])})
	}
	at := 0
	for _, f := range k.plain {
		switch {
		case f == "owner" || isAPILink(f):
			body = append(body, kv{f, json.RawMessage("null")}) // заполнят owners и links
		default:
			v := values[at]
			at++
			if b, ok := v.([16]byte); ok {
				v = uuid.UUID(b).String()
			}
			body = append(body, kv{f, raw(v)})
		}
	}
	if k.rule != "" {
		d := json.RawMessage(data)
		if !rawTruthy(d) { // row.data or {}
			d = json.RawMessage("{}")
		}
		body = append(body, kv{"data", d})
	}
	for i, slot := range k.images {
		var v *string
		if images[i] != nil && *images[i] != "" {
			v = images[i]
		}
		body = append(body, kv{slot + "_url", raw(v)})
	}
	return apiRow{id: id, body: body}, nil
}

// apiBodies — тела объектов: владелец предмета, связи заготовки сцены и версия.
func (s *Server) apiBodies(ctx context.Context, q querier, k apiKind, rows []apiRow) ([]ordered, error) {
	ids := make([]uuid.UUID, len(rows))
	for i, r := range rows {
		ids[i] = r.id
	}
	owners := map[uuid.UUID]json.RawMessage{}
	if k.name == "items" && len(ids) > 0 {
		list, err := q.Query(ctx, `SELECT ii.item_id, i.character_id, i.npc_id FROM inventory_item ii
			JOIN inventory i ON i.id = ii.inventory_id WHERE ii.item_id = ANY($1)`, ids)
		if err != nil {
			return nil, err
		}
		for list.Next() {
			var item uuid.UUID
			var hero, npc *uuid.UUID
			if err := list.Scan(&item, &hero, &npc); err != nil {
				list.Close()
				return nil, err
			}
			switch {
			case hero != nil:
				owners[item], _ = json.Marshal(map[string]string{"kind": "characters", "id": hero.String()})
			case npc != nil:
				owners[item], _ = json.Marshal(map[string]string{"kind": "npcs", "id": npc.String()})
			}
		}
		list.Close()
		if err := list.Err(); err != nil {
			return nil, err
		}
	}
	links := map[uuid.UUID]map[string][]string{}
	if k.name == "expositions" {
		for _, id := range ids {
			links[id] = map[string][]string{"npc_ids": {}, "item_ids": {}}
		}
		for _, l := range apiLinks {
			if len(ids) == 0 {
				break
			}
			list, err := q.Query(ctx, `SELECT scene_exposure_id, `+l.column+` FROM `+l.table+` WHERE scene_exposure_id = ANY($1)`, ids)
			if err != nil {
				return nil, err
			}
			for list.Next() {
				var owner, linked uuid.UUID
				if err := list.Scan(&owner, &linked); err != nil {
					list.Close()
					return nil, err
				}
				links[owner][l.field] = append(links[owner][l.field], linked.String())
			}
			list.Close()
			if err := list.Err(); err != nil {
				return nil, err
			}
		}
	}
	out := make([]ordered, len(rows))
	for i, r := range rows {
		body := r.body
		if owner, ok := owners[r.id]; ok {
			body = body.with("owner", owner)
		}
		for field, values := range links[r.id] {
			slices.Sort(values)
			raw, _ := json.Marshal(values)
			body = body.with(field, raw)
		}
		version, err := fingerprint(body)
		if err != nil {
			return nil, err
		}
		raw, _ := json.Marshal(version)
		out[i] = body.with("version", raw)
	}
	return out, nil
}

func (s *Server) apiObject(ctx context.Context, q querier, k apiKind, scenario, id uuid.UUID, lock bool) (ordered, error) {
	sql := `SELECT ` + k.columns() + ` FROM ` + k.table + ` WHERE id = $1 AND ` + k.scope("$2")
	if lock {
		sql += ` FOR UPDATE OF ` + k.table
	}
	row, err := k.scan(q.QueryRow(ctx, sql, id, scenario))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, objectNotInScenario
	}
	if err != nil {
		return nil, err
	}
	bodies, err := s.apiBodies(ctx, q, k, []apiRow{row})
	if err != nil {
		return nil, err
	}
	return bodies[0], nil
}

// apiQuery — параметры строки запроса с проверкой, как у FastAPI.
func (in *apiInput) query(name string) (string, bool) {
	v, ok := in.r.URL.Query()[name]
	if !ok || len(v) == 0 {
		return "", false
	}
	return v[len(v)-1], true
}

func (in *apiInput) queryBool(name string) bool {
	v, ok := in.query(name)
	if !ok {
		return false
	}
	raw, _ := json.Marshal(v)
	b, kind := laxBool(raw)
	if kind != "" {
		in.problems = append(in.problems, problem{Type: "bool_parsing", Loc: []any{"query", name},
			Msg: "Input should be a valid boolean, unable to interpret input"})
	}
	return b
}

func (in *apiInput) queryInt(name string, fallback, low, high int) int {
	v, ok := in.query(name)
	if !ok {
		return fallback
	}
	b := &Body{fields: map[string]json.RawMessage{}}
	b.fields[name], _ = json.Marshal(v)
	n := b.number(name, false)
	if n == nil {
		for _, p := range b.problems {
			in.problems = append(in.problems, problem{Type: p.Type, Loc: []any{"query", name}, Msg: p.Msg})
		}
		return fallback
	}
	switch {
	case *n < low:
		in.problems = append(in.problems, problem{Type: "greater_than_equal", Loc: []any{"query", name},
			Msg: fmt.Sprintf("Input should be greater than or equal to %d", low)})
	case high > 0 && *n > high:
		in.problems = append(in.problems, problem{Type: "less_than_equal", Loc: []any{"query", name},
			Msg: fmt.Sprintf("Input should be less than or equal to %d", high)})
	}
	return *n
}

func (s *Server) apiList(w http.ResponseWriter, r *http.Request) {
	c, err := s.apiWho(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	in := apiInput{r: r}
	scenario := in.id("scenario_id")
	k := apiKindOf(in.literal("kind", apiKindNames))
	q, _ := in.query("q")
	tag, _ := in.query("tag")
	full := in.queryBool("full")
	limit := in.queryInt("limit", 100, 1, 200)
	offset := in.queryInt("offset", 0, 0, 0)
	if err := in.err(); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	if err := c.need("read"); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	if _, err := s.apiScenario(ctx, c, scenario, false); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	sql := `SELECT ` + k.columns() + ` FROM ` + k.table + ` WHERE ` + k.scope("$1")
	args := []any{scenario}
	if q = pyStrip(q); q != "" {
		safe := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(q)
		sql += ` AND name ILIKE $2 ESCAPE '\'`
		args = append(args, "%"+safe+"%")
	}
	rows, err := s.DB.Query(ctx, sql+` ORDER BY name ASC, id`, args...)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	all, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (apiRow, error) { return k.scan(row) })
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	if tag != "" { // теги лежат в JSON — отбираем здесь
		kept := all[:0]
		for _, row := range all {
			var tags []any
			_ = json.Unmarshal(row.body.get("tags"), &tags)
			if slices.Contains(tags, any(tag)) {
				kept = append(kept, row)
			}
		}
		all = kept
	}
	start, stop := min(offset, len(all)), min(offset+limit, len(all))
	bodies, err := s.apiBodies(ctx, s.DB, k, all[start:stop])
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	items := make([]ordered, len(bodies))
	for i, b := range bodies {
		if full {
			items[i] = b
			continue
		}
		var short ordered
		for _, key := range []string{"id", "name", "tags", "version", "parent_location_id", "parent_note_id", "location_id", "owner"} {
			if v := b.get(key); v != nil {
				short = append(short, kv{key, v})
			}
		}
		items[i] = short
	}
	s.answer(w, r, map[string]any{"total": len(all), "items": items}, nil)
}

func (s *Server) apiGet(w http.ResponseWriter, r *http.Request) {
	c, err := s.apiWho(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	in := apiInput{r: r}
	scenario := in.id("scenario_id")
	k := apiKindOf(in.literal("kind", apiKindNames))
	id := in.id("object_id")
	if err := in.err(); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	if err := c.need("read"); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	if _, err := s.apiScenario(ctx, c, scenario, false); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	out, err := s.apiObject(ctx, s.DB, k, scenario, id, false)
	s.answer(w, r, out, err)
}

// ── запись ────────────────────────────────────────────────────────────────────

func unprocessable(detail string) failure {
	return failure{status: http.StatusUnprocessableEntity, detail: detail}
}

// checkFields — _check_fields: лишнее для вида поле, пустое имя; tags: null — пустой список.
func (k apiKind) checkFields(f *apiFields) error {
	var extra []string
	allowed := k.writable()
	for _, name := range f.order {
		if !slices.Contains(allowed, name) {
			extra = append(extra, name)
		}
	}
	if len(extra) > 0 {
		slices.Sort(extra)
		return unprocessable("Нельзя менять: " + strings.Join(extra, ", ") + ". Можно: " + strings.Join(allowed, ", "))
	}
	if f.has("name") {
		if name, _ := f.vals["name"].(string); pyStrip(name) == "" {
			return unprocessable("Имя не может быть пустым")
		}
	}
	if f.has("tags") && f.vals["tags"] == nil {
		f.vals["tags"] = []string{}
	}
	return nil
}

// apiChecked — _checked: поля правил проверяют те же правила, что и в редакторе. Сохранённый
// с замечаниями объект править можно: отклоняются только замечания, которых до правки не было.
func (s *Server) apiChecked(ctx context.Context, sc Scenario, k apiKind, data map[string]any, tags []string,
	old map[string]any) (map[string]any, []string, error) {
	rule, err := checkedRule(sc.RuleID)
	if err != nil {
		return nil, nil, err
	}
	res, err := s.Rules.CheckCard(ctx, rule, k.rule, EntityPayload{Data: data, Tags: tags})
	if err != nil {
		return nil, nil, err
	}
	if !res.OK {
		type said struct{ path, message string }
		pairs := func(raw []json.RawMessage) ([]said, []map[string]json.RawMessage) {
			var keys []said
			var out []map[string]json.RawMessage
			for _, it := range raw {
				var m map[string]json.RawMessage
				_ = json.Unmarshal(it, &m)
				p, msg := m["path"], m["message"]
				if p == nil {
					p = json.RawMessage("null")
				}
				if msg == nil {
					msg = json.RawMessage("null")
				}
				keys = append(keys, said{string(p), string(msg)})
				out = append(out, map[string]json.RawMessage{"path": p, "message": msg})
			}
			return keys, out
		}
		var known []said
		if old != nil {
			before, err := s.Rules.CheckCard(ctx, rule, k.rule, EntityPayload{Data: old, Tags: tags})
			if err != nil {
				return nil, nil, err
			}
			known, _ = pairs(before.Issues)
		}
		keys, all := pairs(res.Issues)
		issues := []map[string]json.RawMessage{}
		for i, key := range keys {
			if !slices.Contains(known, key) {
				issues = append(issues, all[i])
			}
		}
		if len(issues) > 0 || len(known) == 0 {
			return nil, nil, detailed{status: http.StatusUnprocessableEntity,
				detail: map[string]any{"message": "Правила игры не приняли data", "issues": issues}}
		}
	}
	out := make(map[string]any, len(res.Result.Data)+1)
	for key, v := range res.Result.Data {
		out[key] = v
	}
	if grid, ok := data["map_grid"]; ok { // сетка карты — не поле правил, правила её выбрасывают
		out["map_grid"] = grid
	}
	return out, orEmptyStrings(res.Result.Tags), nil
}

// apiInScenario — _in_scenario: все ли объекты есть в этом сценарии.
func apiInScenario(ctx context.Context, tx pgx.Tx, scenario uuid.UUID, kind string, ids []uuid.UUID, what string) error {
	if len(ids) == 0 {
		return nil
	}
	k := apiKindOf(kind)
	var found []uuid.UUID
	if err := tx.QueryRow(ctx, `SELECT coalesce(array_agg(id), '{}') FROM `+k.table+` WHERE id = ANY($1) AND `+k.scope("$2"),
		ids, scenario).Scan(&found); err != nil {
		return err
	}
	var missing []string
	for _, id := range ids {
		if !slices.Contains(found, id) && !slices.Contains(missing, id.String()) {
			missing = append(missing, id.String())
		}
	}
	if len(missing) > 0 {
		slices.Sort(missing)
		return unprocessable(what + ": нет в этом сценарии: " + strings.Join(missing, ", "))
	}
	return nil
}

// apiNoCycle — объект не может оказаться внутри самого себя.
func apiNoCycle(ctx context.Context, tx pgx.Tx, table, column string, self uuid.UUID, parent *uuid.UUID) error {
	seen := map[uuid.UUID]bool{self: true}
	for parent != nil {
		if seen[*parent] {
			return unprocessable(column + ": объект не может лежать внутри самого себя")
		}
		seen[*parent] = true
		var next *uuid.UUID
		err := tx.QueryRow(ctx, `SELECT `+column+` FROM `+table+` WHERE id = $1`, *parent).Scan(&next)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		parent = next
	}
	return nil
}

// apiApply — _apply: переданные поля, кроме data и тегов. wrote — изменилась сама строка.
func apiApply(ctx context.Context, tx pgx.Tx, scenario uuid.UUID, k apiKind, id uuid.UUID, f *apiFields) (wrote bool, err error) {
	var sets []string
	args := []any{id}
	for _, field := range f.order {
		if field == "data" || field == "tags" || field == "owner" || isAPILink(field) {
			continue
		}
		v := f.vals[field]
		if target, ok := apiReferences[field]; ok && v != nil {
			ref := v.(uuid.UUID)
			if err := apiInScenario(ctx, tx, scenario, target, []uuid.UUID{ref}, field); err != nil {
				return false, err
			}
			if strings.HasPrefix(field, "parent_") {
				if err := apiNoCycle(ctx, tx, k.table, field, id, &ref); err != nil {
					return false, err
				}
			}
		}
		if field == "location_id" && v == nil {
			return false, unprocessable("location_id обязателен")
		}
		switch {
		case slices.Contains(k.texts, field):
			if text, ok := v.(string); ok {
				v = safeHTML(text)
			}
		case field == "name":
			v = pyStrip(v.(string))
		}
		args = append(args, v)
		sets = append(sets, fmt.Sprintf("%s = $%d", field, len(args)))
	}
	if len(sets) > 0 {
		if _, err := tx.Exec(ctx, `UPDATE `+k.table+` SET `+strings.Join(sets, ", ")+` WHERE id = $1`, args...); err != nil {
			return false, err
		}
		wrote = true
	}
	for _, l := range apiLinks {
		if !f.has(l.field) {
			continue
		}
		var ids []uuid.UUID
		for _, id := range f.uuids(l.field) {
			if !slices.Contains(ids, id) {
				ids = append(ids, id)
			}
		}
		if err := apiInScenario(ctx, tx, scenario, l.target, ids, l.field); err != nil {
			return wrote, err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM `+l.table+` WHERE scene_exposure_id = $1`, id); err != nil {
			return wrote, err
		}
		if len(ids) > 0 {
			if _, err := tx.Exec(ctx, `INSERT INTO `+l.table+` (scene_exposure_id, `+l.column+`)
				SELECT $1, unnest($2::uuid[])`, id, ids); err != nil {
				return wrote, err
			}
		}
	}
	if f.has("owner") {
		owner, _ := f.vals["owner"].(*apiOwner)
		if owner != nil {
			if err := apiInScenario(ctx, tx, scenario, owner.kind, []uuid.UUID{owner.id}, "owner"); err != nil {
				return wrote, err
			}
		}
		if err := releaseItem(ctx, tx, id); err != nil {
			return wrote, err
		}
		if owner != nil {
			column := "npc_id"
			if owner.kind == "characters" {
				column = "character_id"
			}
			container, err := defaultContainer(ctx, tx, &scenario, column, owner.id)
			if err != nil {
				return wrote, err
			}
			if _, err := placeItem(ctx, tx, id, container, nil, nil); err != nil {
				return wrote, err
			}
		}
	}
	return wrote, nil
}

// apiTouched — отметка правки заготовки: заготовка сцены её не ставит, персонаж — во всех своих сценариях.
func apiTouched(ctx context.Context, tx pgx.Tx, k apiKind, scenario, id uuid.UUID) error {
	switch k.name {
	case "expositions":
		return nil
	case "characters":
		var ids []uuid.UUID
		if err := tx.QueryRow(ctx, `SELECT coalesce(array_agg(scenario_id), '{}') FROM character_scenario
			WHERE character_id = $1`, id).Scan(&ids); err != nil {
			return err
		}
		return TouchEdited(ctx, tx, ids...)
	}
	return TouchEdited(ctx, tx, scenario)
}

func tagStrings(raw json.RawMessage) []string {
	var tags []string
	for _, t := range jsonStrings(raw) {
		tags = append(tags, t)
	}
	return orEmptyStrings(tags)
}

// apiLive — правка запущенной игры встаёт в очередь стола; после записи стол узнаёт о ней.
func (s *Server) apiLive(ctx context.Context, sc Scenario) (func(), error) {
	if !sc.IsSnapshot {
		return func() {}, nil
	}
	return s.LiveQueue(ctx, sc.ID)
}

func (s *Server) apiCreate(w http.ResponseWriter, r *http.Request) {
	body, err := readAPIBody(r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	c, err := s.apiWho(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	in := apiInput{r: r}
	scenario := in.id("scenario_id")
	k := apiKindOf(in.literal("kind", apiKindNames))
	f := in.fields(body, false)
	if err := in.err(); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	if err := c.need("write"); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	sc, err := s.apiScenario(ctx, c, scenario, true)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	release, err := s.apiLive(ctx, sc)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	made, err := s.apiCreateObject(ctx, r, c, sc, k, f)
	release()
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	s.notify(ctx, sc, k.live, nil)
	write(w, http.StatusCreated, made)
}

func (s *Server) apiCreateObject(ctx context.Context, r *http.Request, c *apiCaller, sc Scenario, k apiKind, f *apiFields) (ordered, error) {
	if err := k.checkFields(f); err != nil {
		return nil, err
	}
	required := []string{"name"}
	if k.name == "expositions" {
		required = []string{"name", "location_id"}
	}
	for _, field := range required {
		if f.vals[field] == nil {
			return nil, unprocessable("Нужно поле " + field)
		}
	}
	tags := []string{}
	if t, ok := f.vals["tags"].([]string); ok {
		tags = t
	}
	var data map[string]any
	if k.rule != "" {
		sent, _ := f.vals["data"].(map[string]any)
		if sent == nil {
			sent = map[string]any{}
		}
		var err error
		if data, tags, err = s.apiChecked(ctx, sc, k, sent, tags, nil); err != nil {
			return nil, err
		}
	}
	return inTx(ctx, s, func(tx pgx.Tx) (ordered, error) {
		id := uuid.New()
		name := pyStrip(f.vals["name"].(string))
		if k.name == "expositions" {
			place := f.vals["location_id"].(uuid.UUID)
			if err := apiInScenario(ctx, tx, sc.ID, "locations", []uuid.UUID{place}, "location_id"); err != nil {
				return nil, err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO scene_exposure (id, scenario_id, name, order_num, tags, location_id)
				VALUES ($1, $2, $3, 0, $4, $5)`, id, sc.ID, name, jsonText(tags), place); err != nil {
				return nil, err
			}
		} else {
			var err error
			if tags, err = NewTags(ctx, tx, r, sc.ID, tags); err != nil {
				return nil, err
			}
			tagsJSON := jsonText(orEmptyStrings(tags))
			switch k.name {
			case "locations":
				_, err = tx.Exec(ctx, `INSERT INTO location (id, scenario_id, name, description_for_master,
					description_for_players, is_shown, is_start, data, tags) VALUES ($1, $2, $3, '', '', false, false, $4, $5)`,
					id, sc.ID, name, jsonText(data), tagsJSON)
			case "npcs", "items":
				_, err = tx.Exec(ctx, `INSERT INTO `+k.table+` (id, scenario_id, name, description_for_master,
					description_for_players, data, tags) VALUES ($1, $2, $3, '', '', $4, $5)`, id, sc.ID, name, jsonText(data), tagsJSON)
			case "characters":
				_, err = tx.Exec(ctx, `INSERT INTO player_character (id, name, data, tags) VALUES ($1, $2, $3, $4)`,
					id, name, jsonText(data), tagsJSON)
				if err == nil {
					_, err = tx.Exec(ctx, `INSERT INTO character_scenario (character_id, scenario_id, origin)
						VALUES ($1, $2, 'native')`, id, sc.ID)
				}
			case "notes":
				_, err = tx.Exec(ctx, `INSERT INTO note (id, scenario_id, name, sort_order, tags) VALUES ($1, $2, $3, 0, $4)`,
					id, sc.ID, name, tagsJSON)
			}
			if err != nil {
				return nil, err
			}
			if k.front != "" {
				if err := FrontTags(ctx, tx, sc.ID, k.front, id, nil, tags); err != nil {
					return nil, err
				}
			}
			if err := TouchEdited(ctx, tx, sc.ID); err != nil {
				return nil, err
			}
		}
		if _, err := apiApply(ctx, tx, sc.ID, k, id, f); err != nil {
			return nil, err
		}
		made, err := s.apiObject(ctx, tx, k, sc.ID, id, false)
		if err != nil {
			return nil, err
		}
		name = ""
		_ = json.Unmarshal(made.get("name"), &name)
		return made, apiJournal(ctx, tx, c, sc.ID, k.name, id, &name, "create", nil, nil)
	})
}

func (s *Server) apiPatch(w http.ResponseWriter, r *http.Request) {
	body, err := readAPIBody(r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	c, err := s.apiWho(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	in := apiInput{r: r}
	scenario := in.id("scenario_id")
	k := apiKindOf(in.literal("kind", apiKindNames))
	id := in.id("object_id")
	f := in.fields(body, true)
	if err := in.err(); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	if err := c.need("write"); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	sc, err := s.apiScenario(ctx, c, scenario, true)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	release, err := s.apiLive(ctx, sc)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	after, err := s.apiUpdate(ctx, c, sc, k, id, f)
	release()
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	s.notify(ctx, sc, k.live, nil)
	s.answer(w, r, after, nil)
}

var staleObject = "Объект изменился после того, как его прочитали. Перечитайте и повторите"

func (s *Server) apiUpdate(ctx context.Context, c *apiCaller, sc Scenario, k apiKind, id uuid.UUID, f *apiFields) (ordered, error) {
	if err := k.checkFields(f); err != nil {
		return nil, err
	}
	return inTx(ctx, s, func(tx pgx.Tx) (ordered, error) {
		before, err := s.apiObject(ctx, tx, k, sc.ID, id, true)
		if err != nil {
			return nil, err
		}
		var version string
		_ = json.Unmarshal(before.get("version"), &version)
		if f.version != nil && *f.version != version {
			return nil, detailed{status: http.StatusConflict, detail: map[string]any{"message": staleObject, "version": version}}
		}
		oldTags := tagStrings(before.get("tags"))
		tags := oldTags
		if t, ok := f.vals["tags"].([]string); ok {
			tags = t
		}
		kept := []string{}
		for _, t := range tags {
			if !slices.Contains(f.removeTags, t) {
				kept = append(kept, t)
			}
		}
		tags = kept
		for _, t := range f.addTags {
			if !slices.Contains(tags, t) {
				tags = append(tags, t)
			}
		}
		wrote := false
		changes, _ := f.vals["data"].(map[string]any)
		switch {
		case len(changes) > 0:
			var old map[string]any
			_ = decodeNumbers(before.get("data"), &old)
			if old == nil {
				old = map[string]any{}
			}
			data := map[string]any{}
			for key, v := range old {
				data[key] = v
			}
			for key, v := range changes {
				data[key] = v
			}
			for key, v := range data {
				if v == nil {
					delete(data, key)
				}
			}
			newData, newTags, err := s.apiChecked(ctx, sc, k, data, tags, old)
			if err != nil {
				return nil, err
			}
			if _, err := tx.Exec(ctx, `UPDATE `+k.table+` SET data = $2, tags = $3 WHERE id = $1`,
				id, jsonText(newData), jsonText(newTags)); err != nil {
				return nil, err
			}
			tags, wrote = newTags, true
		case !reflect.DeepEqual(tags, oldTags):
			if _, err := tx.Exec(ctx, `UPDATE `+k.table+` SET tags = $2 WHERE id = $1`, id, jsonText(tags)); err != nil {
				return nil, err
			}
			wrote = true
		}
		if wrote && k.front != "" {
			if err := FrontTags(ctx, tx, sc.ID, k.front, id, oldTags, tags); err != nil {
				return nil, err
			}
		}
		applied, err := apiApply(ctx, tx, sc.ID, k, id, f)
		if err != nil {
			return nil, err
		}
		if wrote || applied {
			if err := apiTouched(ctx, tx, k, sc.ID, id); err != nil {
				return nil, err
			}
		}
		after, err := s.apiObject(ctx, tx, k, sc.ID, id, false)
		if err != nil {
			return nil, err
		}
		old, changed := ordered{}, ordered{}
		for _, p := range after {
			if p.key == "version" || sameJSON(before.get(p.key), p.val) {
				continue
			}
			prev := before.get(p.key)
			if prev == nil {
				prev = json.RawMessage("null")
			}
			old, changed = append(old, kv{p.key, prev}), append(changed, p)
		}
		if len(changed) > 0 {
			var name *string
			_ = json.Unmarshal(after.get("name"), &name)
			if err := apiJournal(ctx, tx, c, sc.ID, k.name, id, name, "update", old, changed); err != nil {
				return nil, err
			}
		}
		return after, nil
	})
}

func (s *Server) apiImage(w http.ResponseWriter, r *http.Request) {
	c, err := s.apiWho(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	in := apiInput{r: r}
	scenario := in.id("scenario_id")
	k := apiKindOf(in.literal("kind", apiKindNames))
	id := in.id("object_id")
	slot := in.literal("slot", []string{"icon", "img", "map"})
	file, err := uploadedFile(r, "file")
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	if file == nil {
		in.problems = append(in.problems, problem{Type: "missing", Loc: []any{"body", "file"}, Msg: "Field required"})
	}
	if err := in.err(); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	if err := c.need("write"); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	sc, err := s.apiScenario(ctx, c, scenario, true)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	if !slices.Contains(k.images, slot) {
		have := strings.Join(k.images, ", ")
		if have == "" {
			have = "никаких"
		}
		s.answer(w, r, nil, unprocessable("У "+k.name+" нет картинки "+slot+". Есть: "+have))
		return
	}
	before, err := s.apiObject(ctx, s.DB, k, scenario, id, false)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	// Файл пишем до очереди: стол не должен ждать загрузку картинки.
	url, err := s.savePicture(file, k.folder+"/"+slot, id.String())
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	release, err := s.apiLive(ctx, sc)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	column := slot + "_url"
	_, err = inTx(ctx, s, func(tx pgx.Tx) (struct{}, error) {
		if _, err := tx.Exec(ctx, `UPDATE `+k.table+` SET `+column+` = $2 WHERE id = $1`, id, url); err != nil {
			return struct{}{}, err
		}
		if err := apiTouched(ctx, tx, k, sc.ID, id); err != nil {
			return struct{}{}, err
		}
		var name *string
		_ = json.Unmarshal(before.get("name"), &name)
		urlJSON, _ := json.Marshal(url)
		return struct{}{}, apiJournal(ctx, tx, c, sc.ID, k.name, id, name, "image",
			ordered{{column, before.get(column)}}, ordered{{column, urlJSON}})
	})
	release()
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	s.notify(ctx, sc, k.live, nil)
	out, err := s.apiObject(ctx, s.DB, k, scenario, id, false)
	s.answer(w, r, out, err)
}
