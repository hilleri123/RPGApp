package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Карта локации за столом: сетка и рисунок, влитый в карту (scene_manager.py:
// set_location_map_grid, merge_map_overlay; полигоны — app/services/map_polygons.py).

func parseMapAction(b *Body) (wsAction, bool) {
	role, kind, ok := actionBase(b)
	if !ok || role != "master" {
		return wsAction{}, false
	}
	m := sceneMsg{b}
	var act wsAction
	switch kind {
	case "set_location_map_grid":
		act, ok = parseMapGrid(m)
	case "merge_map_overlay":
		act, ok = parseMergeOverlay(m)
	default:
		return wsAction{}, false
	}
	if !ok || b.Err() != nil {
		return wsAction{}, false
	}
	return act, true
}

func parseMapGrid(m sceneMsg) (wsAction, bool) {
	location, ok := m.id("location_id")
	raw := m.b.Raw("map_grid")
	if !ok || raw == nil {
		return wsAction{}, false
	}
	text := string(raw)
	var gridText []byte
	if grid := parseOrdered(&text); grid != nil {
		gridText, _ = json.Marshal(grid)
	} else if isEmptyObject(raw) {
		gridText = []byte("{}") // пустую сетку Python пишет как есть
	} else {
		return wsAction{}, false
	}
	return wsAction{role: "master", kind: "set_location_map_grid", fields: []string{"locations"},
		run: func(ctx context.Context, s *Server, w *liveWorld, _ User) (bool, error) {
			return inTx(ctx, s, func(tx pgx.Tx) (bool, error) {
				var data *string
				err := tx.QueryRow(ctx, `SELECT data::text FROM location WHERE id = $1 AND scenario_id = $2 FOR UPDATE`,
					location, w.scenario).Scan(&data)
				if errors.Is(err, pgx.ErrNoRows) {
					return false, nil
				}
				if err != nil {
					return false, err
				}
				// dict(row.data or {}).
				doc, err := pyDict(data)
				if err != nil {
					return false, err
				}
				next, _ := json.Marshal(doc.with("map_grid", gridText))
				_, err = tx.Exec(ctx, `UPDATE location SET data = $2::text::json WHERE id = $1`, location, string(next))
				return err == nil, err
			})
		}}, true
}

// isEmptyObject — JSON {}: parseOrdered отвечает на него nil.
func isEmptyObject(raw json.RawMessage) bool {
	var empty map[string]json.RawMessage
	return json.Unmarshal(raw, &empty) == nil && empty != nil && len(empty) == 0
}

// pyDict — dict(value or {}) для JSON-объекта из базы: пустое — {}, не объект — ошибка.
func pyDict(raw *string) (ordered, error) {
	if raw == nil || !truthyJSON(*raw) {
		return ordered{}, nil
	}
	out := parseOrdered(raw)
	if out == nil {
		return nil, errNotDict
	}
	return out, nil
}

var errNotDict = errors.New("ожидался объект JSON")

func parseMergeOverlay(m sceneMsg) (wsAction, bool) {
	overlay, ok := m.id("overlay_id")
	if !ok {
		return wsAction{}, false
	}
	return sceneAction("merge_map_overlay", []string{"locations", "map_overlays", "scenes"},
		func(ctx context.Context, sw *sceneWork) (bool, error) {
			found, err := sw.s.mergeOverlay(ctx, sw.tx, sw.w, overlay)
			if err != nil || !found {
				return false, err
			}
			// Влитый рисунок стал частью карты: отдельно его больше нет (delete_map_overlay).
			sw.overlays = func(list []ordered) ([]ordered, bool) {
				out := []ordered{}
				for _, o := range list {
					if id, ok := o.rowID("id"); ok && id == overlay {
						continue
					}
					out = append(out, o)
				}
				return out, true
			}
			for _, sc := range sw.scenes {
				for _, cv := range sc.Canvases {
					cv.MaskIDs = withoutID(cv.MaskIDs, overlay)
				}
			}
			return true, nil
		}), true
}

// mergeOverlay — рисунок дописывается в карту локации, полигоны карты пересобираются.
func (s *Server) mergeOverlay(ctx context.Context, tx pgx.Tx, w *liveWorld, overlay uuid.UUID) (bool, error) {
	rows, err := tx.Query(ctx, `SELECT body::text FROM session_map_overlay WHERE session_id = $1
		ORDER BY coalesce((body->>'_position')::int, 0), ctid`, w.session)
	if err != nil {
		return false, err
	}
	texts, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return false, err
	}
	var body ordered
	for _, t := range texts {
		o := parseOrdered(&t)
		var id string
		if o != nil && json.Unmarshal(o.get("id"), &id) == nil {
			if got, ok := pyUUID(id); ok && got == overlay {
				body = o
				break
			}
		}
	}
	if body == nil {
		return false, nil
	}
	var locText string
	if json.Unmarshal(body.get("location_id"), &locText) != nil {
		return false, errors.New("рисунок без локации")
	}
	location, ok := pyUUID(locText)
	if !ok {
		return false, errors.New("рисунок без локации")
	}
	var mapJSON *string
	err = tx.QueryRow(ctx, `SELECT excalidraw_map_json::text FROM location WHERE id = $1 AND scenario_id = $2 FOR UPDATE`,
		location, w.scenario).Scan(&mapJSON)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	merged, elements, err := appendOverlayElements(mapJSON, body.get("scene"), overlay.String())
	if err != nil {
		return false, err
	}
	existing, err := mapPolygons(ctx, tx, location)
	if err != nil {
		return false, err
	}
	rebuilt, err := elementsToMapObjects(elements, existing)
	if err != nil {
		return false, err
	}
	byInternal := map[string]*mapPolygon{}
	for _, p := range existing {
		if p.InternalID != nil && *p.InternalID != "" {
			byInternal[*p.InternalID] = p
		}
	}
	mergedText, _ := json.Marshal(merged)
	// Сначала карта, потом её полигоны: так же сбрасывает строки SQLAlchemy.
	if _, err := tx.Exec(ctx, `UPDATE location SET excalidraw_map_json = $2::text::json WHERE id = $1
		AND excalidraw_map_json::jsonb IS DISTINCT FROM $2::text::jsonb`, location, string(mergedText)); err != nil {
		return false, err
	}
	seen := map[string]bool{}
	for _, p := range rebuilt {
		key := ""
		if p.InternalID != nil {
			key = *p.InternalID
		}
		seen[key] = true
		points, _ := json.Marshal(p.Points)
		if current := byInternal[key]; key != "" && current != nil {
			// setattr каждого поля: строка пишется, только если что-то в ней поменялось.
			if _, err := tx.Exec(ctx, `UPDATE map_object_polygon SET name = $2, name_is_manual = $3, color = $4,
					polygon_list = $5::text::json, source_location_id = $6, target_location_id = $7, is_shown = $8,
					is_line = $9, is_filled = $10, alpha = $11
				WHERE id = $1 AND (name, name_is_manual, color, polygon_list::jsonb, source_location_id,
					target_location_id, is_shown, is_line, is_filled, alpha)
					IS DISTINCT FROM ($2, $3, $4, $5::text::jsonb, $6, $7, $8, $9, $10, $11)`,
				current.ID, p.Name, p.NameIsManual, p.Color, string(points), location, p.Target, p.IsShown,
				p.IsLine, p.IsFilled, p.Alpha); err != nil {
				return false, err
			}
			continue
		}
		if _, err := tx.Exec(ctx, `INSERT INTO map_object_polygon (id, name, name_is_manual, source_location_id,
				target_location_id, internal_id, is_shown, is_filled, is_line, alpha, color, polygon_list)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12::text::json)`,
			uuid.New(), p.Name, p.NameIsManual, location, p.Target, p.InternalID, p.IsShown, p.IsFilled, p.IsLine,
			p.Alpha, p.Color, string(points)); err != nil {
			return false, err
		}
	}
	for _, p := range existing {
		if p.InternalID != nil && *p.InternalID != "" && !seen[*p.InternalID] {
			if _, err := tx.Exec(ctx, `DELETE FROM map_object_polygon WHERE id = $1`, p.ID); err != nil {
				return false, err
			}
		}
	}
	return true, nil
}

// mapPolygon — строка map_object_polygon, как её видит elements_to_map_objects.
type mapPolygon struct {
	ID           uuid.UUID
	Name         string
	NameIsManual bool
	InternalID   *string
	Color        *string
	Points       []polyPoint
	Target       *uuid.UUID
	IsShown      *bool
	IsLine       *bool
	IsFilled     *bool
	Alpha        *float64
}

type polyPoint struct {
	X pyFloat `json:"x"`
	Y pyFloat `json:"y"`
}

func mapPolygons(ctx context.Context, tx pgx.Tx, location uuid.UUID) ([]*mapPolygon, error) {
	rows, err := tx.Query(ctx, `SELECT id, name, coalesce(name_is_manual, false), internal_id, color,
		target_location_id, is_shown, is_line, is_filled, alpha
		FROM map_object_polygon WHERE source_location_id = $1 ORDER BY ctid FOR UPDATE`, location)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*mapPolygon
	for rows.Next() {
		p := &mapPolygon{}
		if err := rows.Scan(&p.ID, &p.Name, &p.NameIsManual, &p.InternalID, &p.Color, &p.Target, &p.IsShown,
			&p.IsLine, &p.IsFilled, &p.Alpha); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// appendOverlayElements — append_overlay_elements: элементы рисунка дописываются в карту
// с id вида «рисунок:элемент», файлы сливаются. Возвращает карту и её элементы по порядку.
func appendOverlayElements(base *string, overlayScene json.RawMessage, overlayID string) (ordered, []json.RawMessage, error) {
	scene, err := pyDict(base)
	if err != nil {
		return nil, nil, err
	}
	var elements []json.RawMessage
	if raw := scene.get("elements"); rawTruthy(raw) {
		if json.Unmarshal(raw, &elements) != nil {
			return nil, nil, errNotDict
		}
	}
	var files ordered
	if raw := scene.get("files"); rawTruthy(raw) {
		text := string(raw)
		if files = parseOrdered(&text); files == nil {
			return nil, nil, errNotDict
		}
	} else {
		files = ordered{}
	}
	var over ordered
	if rawTruthy(overlayScene) {
		text := string(overlayScene)
		over = parseOrdered(&text)
	}
	if raw := over.get("elements"); rawTruthy(raw) {
		var extra []json.RawMessage
		if json.Unmarshal(raw, &extra) == nil {
			for _, item := range extra {
				text := string(item)
				el := parseOrdered(&text)
				if el == nil {
					continue
				}
				var v any
				_ = decodeNumbers(el.get("id"), &v)
				copied := el.set("id", overlayID+":"+pyStrOf(v))
				if container := el.get("containerId"); rawTruthy(container) {
					var c any
					_ = decodeNumbers(container, &c)
					copied = copied.set("containerId", overlayID+":"+pyStrOf(c))
				}
				raw, _ := json.Marshal(copied)
				elements = append(elements, raw)
			}
		} else if !isJSONObjectOrString(raw) {
			return nil, nil, errNotDict
		}
	}
	if raw := over.get("files"); rawTruthy(raw) {
		text := string(raw)
		extra := parseOrdered(&text)
		if extra == nil {
			return nil, nil, errNotDict
		}
		for _, p := range extra {
			files = files.with(p.key, p.val)
		}
	}
	if elements == nil {
		elements = []json.RawMessage{}
	}
	list, _ := json.Marshal(elements)
	filesText, _ := json.Marshal(files)
	scene = scene.with("elements", list).with("files", filesText)
	if scene.get("appState") == nil {
		state := json.RawMessage("{}")
		if raw := over.get("appState"); rawTruthy(raw) {
			state = raw
		}
		scene = scene.with("appState", state)
	}
	return scene, elements, nil
}

func isJSONObjectOrString(raw json.RawMessage) bool {
	t := strings.TrimSpace(string(raw))
	return strings.HasPrefix(t, "{") || strings.HasPrefix(t, `"`)
}

// pyStrOf — str(value) у Python для значения из JSON.
func pyStrOf(v any) string {
	switch x := v.(type) {
	case nil:
		return "None"
	case string:
		return x
	case bool:
		if x {
			return "True"
		}
		return "False"
	case json.Number:
		return pyNumber(x)
	}
	return pyReprJSON(v)
}

// pyReprJSON — repr списка или словаря из JSON: {'a': 1, 'b': [True, None]}.
func pyReprJSON(v any) string {
	switch x := v.(type) {
	case string:
		return pyStrRepr(x)
	case []any:
		parts := make([]string, len(x))
		for i, it := range x {
			parts[i] = pyReprJSON(it)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case map[string]any:
		// Порядок ключей уже потерян; в подписях карты таких значений не бывает.
		parts := []string{}
		for k, it := range x {
			parts = append(parts, pyStrRepr(k)+": "+pyReprJSON(it))
		}
		return "{" + strings.Join(parts, ", ") + "}"
	}
	return pyStrOf(v)
}

// pyStrRepr — repr(str): одинарные кавычки, двойные — если внутри есть одинарная и нет двойной.
func pyStrRepr(s string) string {
	quote := byte('\'')
	if strings.Contains(s, "'") && !strings.Contains(s, `"`) {
		quote = '"'
	}
	var b strings.Builder
	b.WriteByte(quote)
	for _, r := range s {
		switch {
		case r == '\\':
			b.WriteString(`\\`)
		case r == rune(quote):
			b.WriteByte('\\')
			b.WriteByte(quote)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r < 0x20 || r == 0x7f:
			b.WriteString(fmt.Sprintf(`\x%02x`, r))
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte(quote)
	return b.String()
}

var shapeTypes = map[string]bool{"rectangle": true, "ellipse": true, "diamond": true, "freedraw": true,
	"line": true, "arrow": true}

var autoName = regexp.MustCompile(`(?i)^(rectangle|ellipse|diamond|freedraw|line|arrow) [0-9a-f]{4}$`)

// pyFloatOf — float(el.get(name) or 0).
func pyFloatOf(v any) (float64, error) {
	if !truthy(v) {
		return 0, nil
	}
	switch x := v.(type) {
	case bool:
		return 1, nil
	case json.Number:
		return strconv.ParseFloat(x.String(), 64)
	case string:
		t := strings.TrimSpace(x)
		if strings.ContainsAny(t, "xX_") {
			return 0, errBadFloat
		}
		f, err := strconv.ParseFloat(t, 64)
		if err != nil || math.IsInf(f, 0) || math.IsNaN(f) {
			return 0, errBadFloat
		}
		return f, nil
	}
	return 0, errBadFloat
}

var errBadFloat = errors.New("не число")

type shape map[string]any

func (el shape) float(name string) (float64, error) { return pyFloatOf(el[name]) }

func (el shape) typ() string {
	s, _ := el["type"].(string)
	return s
}

// polygon — _polygon: углы фигуры, эллипс — 32 точками.
func (el shape) polygon() ([]polyPoint, error) {
	x, err := el.float("x")
	if err != nil {
		return nil, err
	}
	y, err := el.float("y")
	if err != nil {
		return nil, err
	}
	w, err := el.float("width")
	if err != nil {
		return nil, err
	}
	h, err := el.float("height")
	if err != nil {
		return nil, err
	}
	p := func(a, b float64) polyPoint { return polyPoint{pyFloat(a), pyFloat(b)} }
	switch el.typ() {
	case "rectangle":
		return []polyPoint{p(x, y), p(x+w, y), p(x+w, y+h), p(x, y+h)}, nil
	case "diamond":
		return []polyPoint{p(x+w/2, y), p(x+w, y+h/2), p(x+w/2, y+h), p(x, y+h/2)}, nil
	case "ellipse":
		cx, cy, rx, ry := x+w/2, y+h/2, math.Abs(w)/2, math.Abs(h)/2
		out := make([]polyPoint, 32)
		for i := range out {
			// float64(…) — без слитного умножения-сложения: иначе последний знак уйдёт от Python.
			out[i] = p(cx+float64(ellipseCos[i]*rx), cy+float64(ellipseSin[i]*ry))
		}
		return out, nil
	case "line", "arrow", "freedraw":
		var out []polyPoint
		points := el["points"]
		if !truthy(points) {
			return out, nil
		}
		list, ok := points.([]any)
		if !ok {
			return nil, errBadFloat
		}
		for _, pt := range list {
			pair, ok := pt.([]any)
			if !ok || len(pair) != 2 {
				return nil, errBadFloat
			}
			px, err := pyFloatStrict(pair[0])
			if err != nil {
				return nil, err
			}
			py, err := pyFloatStrict(pair[1])
			if err != nil {
				return nil, err
			}
			out = append(out, p(x+px, y+py))
		}
		return out, nil
	}
	return nil, nil
}

// pyFloatStrict — float(v) без «or 0»: None — ошибка.
func pyFloatStrict(v any) (float64, error) {
	if v == nil {
		return 0, errBadFloat
	}
	if s, ok := v.(string); ok && strings.TrimSpace(s) == "" {
		return 0, errBadFloat
	}
	return pyFloatOf(v)
}

func (el shape) center() (float64, float64, error) {
	x, err := el.float("x")
	if err != nil {
		return 0, 0, err
	}
	y, err := el.float("y")
	if err != nil {
		return 0, 0, err
	}
	w, err := el.float("width")
	if err != nil {
		return 0, 0, err
	}
	h, err := el.float("height")
	if err != nil {
		return 0, 0, err
	}
	return x + w/2, y + h/2, nil
}

func pointInPolygon(px, py float64, poly []polyPoint) bool {
	inside := false
	n := len(poly)
	if n < 3 {
		return false
	}
	j := n - 1
	for i := 0; i < n; i++ {
		xi, yi := float64(poly[i].X), float64(poly[i].Y)
		xj, yj := float64(poly[j].X), float64(poly[j].Y)
		div := yj - yi
		if div == 0 {
			div = 1e-9
		}
		if (yi > py) != (yj > py) && px < float64(float64((xj-xi)*(py-yi))/div)+xi {
			inside = !inside
		}
		j = i
	}
	return inside
}

func textOf(el shape) string {
	v := el["text"]
	if !truthy(v) {
		return ""
	}
	return pyStrip(pyStrOf(v))
}

func sameValue(a, b any) bool {
	ra, _ := json.Marshal(a)
	rb, _ := json.Marshal(b)
	return string(ra) == string(rb)
}

// labelFor — label_for_element: привязанная подпись, иначе ближайшая к центру подпись внутри фигуры.
func labelFor(el shape, elements []shape) (*string, error) {
	bound := ""
	for _, t := range elements {
		if t.typ() != "text" || truthy(t["isDeleted"]) {
			continue
		}
		if sameValue(t["containerId"], el["id"]) {
			bound = textOf(t)
			break
		}
	}
	if bound != "" {
		return &bound, nil
	}
	poly, err := el.polygon()
	if err != nil {
		return nil, err
	}
	if len(poly) < 3 {
		return nil, nil
	}
	var best *string
	bestDist := 0.0
	cx, cy, err := el.center()
	if err != nil {
		return nil, err
	}
	for _, t := range elements {
		if t.typ() != "text" || truthy(t["isDeleted"]) || truthy(t["containerId"]) {
			continue
		}
		value := textOf(t)
		if value == "" {
			continue
		}
		tx, ty, err := t.center()
		if err != nil {
			return nil, err
		}
		if !pointInPolygon(tx, ty, poly) {
			continue
		}
		dx, dy := tx-cx, ty-cy
		dist := float64(dx*dx) + float64(dy*dy)
		if best == nil || dist < bestDist {
			v := value
			best, bestDist = &v, dist
		}
	}
	return best, nil
}

// polygonName — polygon_name: имя и флаг ручного имени.
func polygonName(prev *mapPolygon, el shape, elements []shape) (string, bool, error) {
	label, err := labelFor(el, elements)
	if err != nil {
		return "", false, err
	}
	id := ""
	if truthy(el["id"]) {
		id = pyStrOf(el["id"])
	}
	if utf8.RuneCountInString(id) > 4 {
		id = string([]rune(id)[:4])
	}
	fallback := el.typ() + " " + id
	if prev != nil && prev.NameIsManual {
		switch {
		case prev.Name != "":
			return prev.Name, true, nil
		case label != nil:
			return *label, true, nil
		}
		return fallback, true, nil
	}
	if label != nil {
		return *label, false, nil
	}
	if prev != nil && prev.Name != "" && !autoName.MatchString(pyStrip(prev.Name)) {
		return prev.Name, false, nil
	}
	return fallback, false, nil
}

// elementsToMapObjects — elements_to_map_objects: полигон на каждую фигуру карты.
func elementsToMapObjects(raw []json.RawMessage, existing []*mapPolygon) ([]*mapPolygon, error) {
	byInternal := map[string]*mapPolygon{}
	for _, p := range existing {
		if p.InternalID != nil && *p.InternalID != "" {
			byInternal[*p.InternalID] = p
		}
	}
	elements := make([]shape, 0, len(raw))
	for _, r := range raw {
		var v any
		if decodeNumbers(r, &v) != nil {
			return nil, errNotDict
		}
		m, _ := v.(map[string]any)
		if m == nil {
			// el.get у не-словаря — AttributeError у Python.
			return nil, errNotDict
		}
		elements = append(elements, shape(m))
	}
	var out []*mapPolygon
	for _, el := range elements {
		if truthy(el["isDeleted"]) || !shapeTypes[el.typ()] {
			continue
		}
		poly, err := el.polygon()
		if err != nil {
			return nil, err
		}
		if len(poly) < 2 {
			continue
		}
		var internal *string
		if id, ok := el["id"].(string); ok {
			internal = &id
		} else if el["id"] != nil {
			return nil, errBadFloat // internal_id — строковая колонка
		}
		var prev *mapPolygon
		if internal != nil {
			prev = byInternal[*internal]
		}
		name, manual, err := polygonName(prev, el, elements)
		if err != nil {
			return nil, err
		}
		color := ""
		if c, ok := el["backgroundColor"].(string); ok {
			color = c
		}
		if color == "" || color == "transparent" || color == "#ffffff00" {
			color = "#6366f1"
			if c, ok := el["strokeColor"].(string); ok && c != "" {
				color = c
			}
		}
		isLine := el.typ() == "line" || el.typ() == "arrow" || el.typ() == "freedraw"
		p := &mapPolygon{InternalID: internal, Name: name, NameIsManual: manual, Points: poly}
		if prev != nil {
			p.Color = &color
			if prev.Color != nil && *prev.Color != "" {
				p.Color = prev.Color
			}
			p.Target, p.IsShown, p.IsLine, p.IsFilled, p.Alpha = prev.Target, prev.IsShown, prev.IsLine, prev.IsFilled, prev.Alpha
		} else {
			shown, filled, alpha := true, !isLine, 0.5
			p.Color, p.IsShown, p.IsLine, p.IsFilled, p.Alpha = &color, &shown, &isLine, &filled, &alpha
		}
		if p.Points == nil {
			p.Points = []polyPoint{}
		}
		out = append(out, p)
	}
	return out, nil
}

// ellipseCos, ellipseSin — math.cos/sin(2*pi*i/32) из Python стола: libm Go может разойтись в последнем знаке.
var ellipseCos = [32]float64{1.0, 0.9807852804032304, 0.9238795325112867, 0.8314696123025452, 0.7071067811865476, 0.5555702330196023, 0.38268343236508984, 0.19509032201612833, 6.123233995736766e-17, -0.1950903220161282, -0.3826834323650897, -0.555570233019602, -0.7071067811865475, -0.8314696123025453, -0.9238795325112867, -0.9807852804032304, -1.0, -0.9807852804032304, -0.9238795325112868, -0.8314696123025455, -0.7071067811865477, -0.5555702330196022, -0.38268343236509034, -0.19509032201612866, -1.8369701987210297e-16, 0.1950903220161283, 0.38268343236509, 0.5555702330196018, 0.7071067811865474, 0.8314696123025452, 0.9238795325112865, 0.9807852804032303}

var ellipseSin = [32]float64{0.0, 0.19509032201612825, 0.3826834323650898, 0.5555702330196022, 0.7071067811865475, 0.8314696123025452, 0.9238795325112867, 0.9807852804032304, 1.0, 0.9807852804032304, 0.9238795325112867, 0.8314696123025455, 0.7071067811865476, 0.5555702330196022, 0.3826834323650899, 0.1950903220161286, 1.2246467991473532e-16, -0.19509032201612836, -0.38268343236508967, -0.555570233019602, -0.7071067811865475, -0.8314696123025452, -0.9238795325112865, -0.9807852804032303, -1.0, -0.9807852804032304, -0.9238795325112866, -0.8314696123025455, -0.7071067811865477, -0.5555702330196022, -0.3826834323650904, -0.19509032201612872}

// pyReprRaw — repr значения из текста JSON, ключи в порядке текста. Повтор ключа — как json.loads:
// значение последнего на месте первого.
func pyReprRaw(raw json.RawMessage) (string, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	out, err := reprNext(dec)
	return out, err == nil
}

func reprNext(dec *json.Decoder) (string, error) {
	t, err := dec.Token()
	if err != nil {
		return "", err
	}
	delim, ok := t.(json.Delim)
	if !ok {
		return pyReprJSON(t), nil
	}
	switch delim {
	case '[':
		parts := []string{}
		for dec.More() {
			p, err := reprNext(dec)
			if err != nil {
				return "", err
			}
			parts = append(parts, p)
		}
		_, err := dec.Token()
		return "[" + strings.Join(parts, ", ") + "]", err
	case '{':
		keys, vals := []string{}, map[string]string{}
		for dec.More() {
			k, err := dec.Token()
			if err != nil {
				return "", err
			}
			key, _ := k.(string)
			v, err := reprNext(dec)
			if err != nil {
				return "", err
			}
			if _, seen := vals[key]; !seen {
				keys = append(keys, key)
			}
			vals[key] = v
		}
		_, err := dec.Token()
		parts := make([]string, len(keys))
		for i, k := range keys {
			parts[i] = pyStrRepr(k) + ": " + vals[k]
		}
		return "{" + strings.Join(parts, ", ") + "}", err
	}
	return "", errors.New("не JSON")
}
