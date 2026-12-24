package core

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/google/uuid"
)

// Холсты сцены и рисунки поверх карты (scene_manager.py: create_scene_canvases … delete_map_overlay).

// locationTree — _location_tree_ids: место и все его подместа, обход стеком, как у Python.
func locationTree(root uuid.UUID, all []innerLocation) []uuid.UUID {
	children := map[uuid.UUID][]uuid.UUID{}
	for _, l := range all {
		if l.ParentLocationID != nil {
			children[*l.ParentLocationID] = append(children[*l.ParentLocationID], l.ID)
		}
	}
	var out []uuid.UUID
	seen := map[uuid.UUID]bool{}
	stack := []uuid.UUID{root}
	for len(stack) > 0 {
		current := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if seen[current] {
			continue
		}
		seen[current] = true
		out = append(out, current)
		stack = append(stack, children[current]...)
	}
	return out
}

// hasMap — _location_has_map: картинка или рисунок с элементами.
func hasMap(l innerLocation) bool {
	if l.MapURL != nil && *l.MapURL != "" {
		return true
	}
	return len(asList(l.ExcalidrawMapJSON["elements"])) > 0
}

func (sc *sceneInner) canvas(id uuid.UUID) *sceneCanvas {
	for _, c := range sc.Canvases {
		if c.ID == id {
			return c
		}
	}
	return nil
}

func parseCanvasAction(b *Body) (wsAction, bool) {
	role, kind, ok := actionBase(b)
	if !ok || role != "master" {
		return wsAction{}, false
	}
	m := sceneMsg{b}
	var act wsAction
	switch kind {
	case "create_scene_canvases":
		act, ok = parseCreateCanvases(m)
	case "delete_scene_canvas":
		act, ok = parseDeleteCanvas(m)
	case "set_shown_canvas":
		act, ok = parseShownCanvas(m)
	case "set_player_canvas":
		act, ok = parsePlayerCanvas(m)
	case "update_scene_canvas":
		act, ok = parseUpdateCanvas(m)
	case "save_map_overlay":
		act, ok = parseSaveOverlay(m)
	case "delete_map_overlay":
		act, ok = parseDeleteOverlay(m)
	default:
		return wsAction{}, false
	}
	if !ok || b.Err() != nil {
		return wsAction{}, false
	}
	return act, true
}

func parseCreateCanvases(m sceneMsg) (wsAction, bool) {
	scene, ok := m.id("scene_id")
	location, okL := m.optID("location_id")
	all := false
	if m.b.Has("all_maps") {
		v := m.b.LaxBool("all_maps")
		if v == nil {
			return wsAction{}, false
		}
		all = *v
	}
	if !ok || !okL {
		return wsAction{}, false
	}
	return sceneAction("create_scene_canvases", []string{"scenes"}, func(ctx context.Context, sw *sceneWork) (bool, error) {
		sc := sw.find(scene)
		if sc == nil {
			return false, nil
		}
		locations, err := sw.rules.allLocations(ctx)
		if err != nil {
			return false, err
		}
		byID := map[uuid.UUID]innerLocation{}
		for _, l := range locations {
			byID[l.ID] = l
		}
		var wanted []uuid.UUID
		switch {
		case all:
			for _, id := range locationTree(sc.LocationID, locations) {
				if l, ok := byID[id]; ok && hasMap(l) {
					wanted = append(wanted, id)
				}
			}
		case location != nil:
			l, ok := byID[*location]
			if !ok || !hasMap(l) {
				return false, nil
			}
			wanted = []uuid.UUID{*location}
		default:
			return false, nil
		}
		existing := map[uuid.UUID]bool{}
		for _, c := range sc.Canvases {
			existing[c.LocationID] = true
		}
		created := false
		for _, id := range wanted {
			if all && existing[id] {
				continue
			}
			name := byID[id].Name
			if name == "" {
				name = "Холст"
			}
			sc.Canvases = append(sc.Canvases, &sceneCanvas{ID: uuid.New(), LocationID: id, Name: name,
				Tokens: []sceneToken{}, MaskIDs: []uuid.UUID{}})
			created = true
			existing[id] = true
		}
		if sc.ShownCanvasID == nil && len(sc.Canvases) > 0 {
			first := sc.Canvases[0].ID
			sc.ShownCanvasID = &first
		}
		return created, nil
	}), true
}

func parseDeleteCanvas(m sceneMsg) (wsAction, bool) {
	scene, ok := m.id("scene_id")
	canvas, okC := m.id("canvas_id")
	if !ok || !okC {
		return wsAction{}, false
	}
	return sceneAction("delete_scene_canvas", []string{"scenes"}, func(_ context.Context, sw *sceneWork) (bool, error) {
		sc := sw.find(scene)
		if sc == nil {
			return false, nil
		}
		kept := []*sceneCanvas{}
		for _, c := range sc.Canvases {
			if c.ID != canvas {
				kept = append(kept, c)
			}
		}
		sc.Canvases = kept
		if sc.ShownCanvasID != nil && *sc.ShownCanvasID == canvas {
			sc.ShownCanvasID = nil
			if len(kept) > 0 {
				first := kept[0].ID
				sc.ShownCanvasID = &first
			}
		}
		players := orderedUUIDs{}
		for _, p := range sc.PlayerCanvas {
			if p.id != canvas {
				players = append(players, p)
			}
		}
		sc.PlayerCanvas = players
		// Рисунки холста уходят вместе с ним; влитое в карту остаётся в карте.
		sw.overlays = func(list []ordered) ([]ordered, bool) {
			out := []ordered{}
			for _, o := range list {
				if id, ok := o.rowID("canvas_id"); ok && id == canvas {
					continue
				}
				out = append(out, o)
			}
			return out, len(out) != len(list)
		}
		return true, nil
	}), true
}

func parseShownCanvas(m sceneMsg) (wsAction, bool) {
	scene, ok := m.id("scene_id")
	canvas, okC := m.id("canvas_id")
	if !ok || !okC {
		return wsAction{}, false
	}
	return sceneAction("set_shown_canvas", []string{"scenes"}, func(_ context.Context, sw *sceneWork) (bool, error) {
		sc := sw.find(scene)
		if sc == nil || sc.canvas(canvas) == nil {
			return false, nil
		}
		sc.ShownCanvasID = &canvas
		return true, nil
	}), true
}

func parsePlayerCanvas(m sceneMsg) (wsAction, bool) {
	scene, ok := m.id("scene_id")
	player, okP := m.id("player_id")
	canvas, okC := m.optID("canvas_id")
	if !ok || !okP || !okC {
		return wsAction{}, false
	}
	return sceneAction("set_player_canvas", []string{"scenes"}, func(_ context.Context, sw *sceneWork) (bool, error) {
		sc := sw.find(scene)
		if sc == nil {
			return false, nil
		}
		key := player.String()
		switch {
		case canvas == nil:
			sc.PlayerCanvas = sc.PlayerCanvas.drop(key)
		case sc.canvas(*canvas) != nil:
			sc.PlayerCanvas = sc.PlayerCanvas.set(key, *canvas)
		default:
			return false, nil
		}
		return true, nil
	}), true
}

func parseUpdateCanvas(m sceneMsg) (wsAction, bool) {
	scene, ok := m.id("scene_id")
	canvas, okC := m.id("canvas_id")
	if !ok || !okC {
		return wsAction{}, false
	}
	var tokens, masks []json.RawMessage
	optList := func(name string, out *[]json.RawMessage) (bool, bool) {
		raw := m.b.Raw(name)
		if raw == nil || isNull(raw) {
			return false, true
		}
		if json.Unmarshal(raw, out) != nil {
			return false, false
		}
		return true, true
	}
	hasTokens, good := optList("tokens", &tokens)
	if !good {
		return wsAction{}, false
	}
	hasMasks, good := optList("mask_ids", &masks)
	if !good {
		return wsAction{}, false
	}
	grid := m.b.LaxBool("grid_on")
	if m.b.Has("grid_on") && m.b.Raw("grid_on") != nil && !isNull(m.b.Raw("grid_on")) && grid == nil {
		return wsAction{}, false
	}
	name := m.b.Str("name", true)
	return sceneAction("update_scene_canvas", []string{"scenes"}, func(_ context.Context, sw *sceneWork) (bool, error) {
		sc := sw.find(scene)
		if sc == nil {
			return false, nil
		}
		cv := sc.canvas(canvas)
		if cv == nil {
			return false, nil
		}
		if hasTokens {
			list := []sceneToken{}
			for _, raw := range tokens {
				tk, err := validToken(raw)
				if err != nil {
					return false, err
				}
				list = append(list, tk)
			}
			cv.Tokens = list
		}
		if grid != nil {
			cv.GridOn = *grid
		}
		if hasMasks {
			list := []uuid.UUID{}
			for _, raw := range masks {
				id, ok := pyUUIDText(raw)
				if !ok {
					return false, errBadMask
				}
				list = append(list, id)
			}
			cv.MaskIDs = list
		}
		if name != nil {
			cv.Name = *name
		}
		return true, nil
	}), true
}

var errBadMask = failure{status: 422, detail: "mask_ids: не UUID"}

// pyUUIDText — UUID(str(item)): строка как у Python, число и прочее — ошибка.
func pyUUIDText(raw json.RawMessage) (uuid.UUID, bool) {
	var v string
	if json.Unmarshal(raw, &v) != nil {
		return uuid.Nil, false
	}
	return pyUUID(v)
}

// validToken — SceneToken.model_validate: тип из четырёх, id, целые клетки, дробные x и y.
func validToken(raw json.RawMessage) (sceneToken, error) {
	b, err := parseBody(raw)
	if err != nil {
		return sceneToken{}, err
	}
	tk := sceneToken{SpanW: 1, SpanH: 1}
	kind := b.Literal("entity_type", []string{"character", "npc", "item", "obstacle"}, false)
	id, ok := reqUUID(b, "entity_id")
	if kind == nil || !ok {
		return tk, errBadToken
	}
	tk.EntityType, tk.EntityID = *kind, id
	for name, out := range map[string]*wholeInt{"col": &tk.Col, "row": &tk.Row, "span_w": &tk.SpanW, "span_h": &tk.SpanH} {
		if b.Has(name) {
			if n := b.number(name, false); n != nil {
				*out = wholeInt(*n)
			}
		}
	}
	for name, out := range map[string]**pyFloat{"x": &tk.X, "y": &tk.Y} {
		if f := b.FloatOrNil(name); f != nil {
			v := pyFloat(*f)
			*out = &v
		}
	}
	if b.Err() != nil {
		return tk, errBadToken
	}
	return tk, nil
}

var errBadToken = failure{status: 422, detail: "фишка холста не разобрана"}

// errBadOverlay — MapOverlay.model_validate упал в самом действии: у Python это исключение, failed=true.
var errBadOverlay = errors.New("рисунок не по модели MapOverlay")

// parseSaveOverlay — SaveMapOverlay: overlay — словарь, модель рисунка проверяется уже в действии.
// Поэтому игрок с этим сообщением получает отказ, а мастер с кривым рисунком — сбой.
func parseSaveOverlay(m sceneMsg) (wsAction, bool) {
	if act, ok := parseSaveOverlayModel(m); ok {
		return act, true
	}
	if raw := m.b.Raw("overlay"); raw == nil || !strings.HasPrefix(strings.TrimSpace(string(raw)), "{") {
		return wsAction{}, false
	}
	return wsAction{role: "master", kind: "save_map_overlay", fields: []string{},
		run: func(context.Context, *Server, *liveWorld, User) (bool, error) { return false, errBadOverlay }}, true
}

func parseSaveOverlayModel(m sceneMsg) (wsAction, bool) {
	raw := m.b.Raw("overlay")
	if raw == nil || isNull(raw) {
		return wsAction{}, false
	}
	o, err := parseBody(raw)
	if err != nil {
		return wsAction{}, false
	}
	// MapOverlay.model_validate({**payload, "id": payload.get("id") or uuid4()}).
	id := uuid.New()
	if v := o.Raw("id"); v != nil && !isNull(v) && truthyJSON(string(v)) {
		got, ok := reqUUID(o, "id")
		if !ok {
			return wsAction{}, false
		}
		id = got
	}
	location, ok := reqUUID(o, "location_id")
	canvas, okC := sceneMsg{o}.optID("canvas_id")
	name := ""
	if o.Has("name") {
		v, good := reqStr(o, "name")
		if !good {
			return wsAction{}, false
		}
		name = v
	}
	scene := json.RawMessage("{}")
	if v := o.Raw("scene"); v != nil {
		o.Object("scene")
		scene = json.RawMessage(orderedText(v))
	}
	if !ok || !okC || o.Err() != nil {
		return wsAction{}, false
	}
	return sceneAction("save_map_overlay", nil, func(_ context.Context, sw *sceneWork) (bool, error) {
		sw.overlays = func(list []ordered) ([]ordered, bool) {
			body := ordered{}.set("id", id.String()).set("location_id", location.String()).
				set("canvas_id", uuidString(canvas)).set("name", name).with("scene", scene)
			for i, cur := range list {
				if got, ok := cur.rowID("id"); ok && got == id {
					body = body.with("location_id", cur.get("location_id")).with("canvas_id", cur.get("canvas_id"))
					list[i] = body
					return list, true
				}
			}
			return append(list, body), true
		}
		return true, nil
	}), true
}

func parseDeleteOverlay(m sceneMsg) (wsAction, bool) {
	overlay, ok := m.id("overlay_id")
	if !ok {
		return wsAction{}, false
	}
	return sceneAction("delete_map_overlay", []string{"scenes"}, func(_ context.Context, sw *sceneWork) (bool, error) {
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
