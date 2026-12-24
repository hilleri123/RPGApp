package core

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
)

// Сокет наблюдателя — /session-obs/ws/{code} (routes/websocket/observers.py). Наблюдатель входит
// без учётной записи, по коду. Сокет держит Go, а за ним, как за сокетом стола, стоит такой же сокет
// к Python: игру ведёт он. Оболочку observer_init Go собирает рядом и сверяет; клиенту пока уходит
// ответ Python.

func (s *Server) observerRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /session-obs/rooms", s.observerRooms)
	mux.HandleFunc("GET /session-obs/ws/{code}", func(w http.ResponseWriter, r *http.Request) {
		if !websocket.IsWebSocketUpgrade(r) {
			s.toPython(w, r)
			return
		}
		s.observerSocket(w, r)
	})
}

func (s *Server) observerSocket(w http.ResponseWriter, r *http.Request) {
	ws, err := lobbyUpgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	client := &lobbyConn{ws: ws}
	code := r.PathValue("code")
	if s.NoPython {
		s.observerAlone(context.WithoutCancel(r.Context()), code, client, ws)
		return
	}
	up, closeCode := s.dialPython(r, "/session-obs/ws/"+code, nil, false)
	if up == nil {
		client.close(closeCode)
		return
	}
	upstream := &lobbyConn{ws: up}
	ctx := context.WithoutCancel(r.Context())
	trail := &shadowTrail{}

	stop := make(chan struct{})
	defer close(stop)
	go keepAlive(client, stop)
	_ = ws.SetReadDeadline(time.Now().Add(3 * lobbyPing))
	ws.SetPongHandler(func(string) error { return ws.SetReadDeadline(time.Now().Add(3 * lobbyPing)) })

	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			kind, raw, err := up.ReadMessage()
			if err != nil {
				client.closeWith(closeOf(err))
				return
			}
			if kind == websocket.TextMessage {
				raw = s.observerFor(ctx, code, trail, slices.Clone(raw))
			}
			if client.writeKind(kind, raw) != nil {
				_ = up.Close()
				return
			}
		}
	}()
	for {
		kind, raw, err := ws.ReadMessage()
		if err != nil {
			upstream.closeWith(closeOf(err))
			break
		}
		_ = ws.SetReadDeadline(time.Now().Add(3 * lobbyPing))
		if upstream.writeKind(kind, raw) != nil {
			break
		}
	}
	<-done
	_ = ws.Close()
	_ = up.Close()
}

// observerFor — что получит наблюдатель вместо observer_init и observer_update Python: сборку Go,
// а если Go не взялся — сообщение Python. Почту и Telegram мастера и игроков экран по коду не
// получает ни в том, ни в другом: Python отдавал их всем, кто знает код. Сверка — в журнал.
func (s *Server) observerFor(ctx context.Context, code string, trail *shadowTrail, python []byte) []byte {
	var head struct {
		MsgType string   `json:"msg_type"`
		Fields  []string `json:"fields"`
	}
	if json.Unmarshal(python, &head) != nil || (head.MsgType != "observer_init" && head.MsgType != "observer_update") {
		return python
	}
	seq := trail.push(python)
	build := func(ctx context.Context) ([]byte, string, error) {
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if head.MsgType == "observer_init" {
			return s.observerInit(ctx, code)
		}
		return s.observerUpdate(ctx, code, head.Fields)
	}
	if s.PythonShell {
		go func() {
			built, session, err := build(ctx)
			s.shadowVerdict(trail, seq, head.MsgType, session, "observer", head.Fields, "python",
				heroesByID(built), err, heroesByID(python))
		}()
		return python
	}
	built, session, err := build(ctx)
	sent := "go"
	if err != nil {
		sent = "python"
	}
	go s.shadowVerdict(trail, seq, head.MsgType, session, "observer", head.Fields, sent,
		heroesByID(built), err, heroesByID(python))
	if err != nil {
		return withoutContacts(python)
	}
	return withoutContacts(built)
}

// withoutContacts — email и telegram_id в session и players становятся null: вид сообщения тот же.
func withoutContacts(raw []byte) []byte {
	var msg map[string]any
	if decodeNumbers(raw, &msg) != nil {
		return raw
	}
	var scrub func(v any)
	scrub = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			for k, val := range x {
				if k == "email" || k == "telegram_id" {
					x[k] = nil
					continue
				}
				scrub(val)
			}
		case []any:
			for _, item := range x {
				scrub(item)
			}
		}
	}
	scrub(msg["session"])
	scrub(msg["players"])
	out, err := json.Marshal(msg)
	if err != nil {
		return raw
	}
	return out
}

// heroesByID — персонажи сценария по id: Python читает их связкой без ORDER BY, порядок между ними случаен.
func heroesByID(raw []byte) []byte {
	var msg map[string]any
	if raw == nil || json.Unmarshal(raw, &msg) != nil {
		return raw
	}
	if list, ok := msg["characters"].([]any); ok {
		sort.SliceStable(list, func(i, j int) bool {
			a, _ := asMap(list[i])["id"].(string)
			b, _ := asMap(list[j])["id"].(string)
			return a < b
		})
	}
	out, _ := json.Marshal(msg)
	return out
}

// observerSession — find_observer_session_id: идущая игра, где есть наблюдатель с этим кодом.
func (s *Server) observerSession(ctx context.Context, code string) (uuid.UUID, error) {
	rows, err := s.DB.Query(ctx, `SELECT id, launched_scenario_id FROM game_session WHERE is_active IS true`)
	if err != nil {
		return uuid.Nil, err
	}
	type game struct {
		id       uuid.UUID
		launched *uuid.UUID
	}
	var games []game
	for rows.Next() {
		var g game
		if err := rows.Scan(&g.id, &g.launched); err != nil {
			rows.Close()
			return uuid.Nil, err
		}
		games = append(games, g)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return uuid.Nil, err
	}
	norm := normCode(code)
	var found []uuid.UUID
	for _, g := range games {
		text, err := s.Redis.Do(ctx, "JSON.GET", sessionKey(g.id, g.launched), "$.observers").Text()
		if err != nil {
			continue
		}
		var lists [][]struct {
			Code string `json:"code"`
		}
		if json.Unmarshal([]byte(text), &lists) != nil {
			continue
		}
		for _, list := range lists {
			for _, o := range list {
				if normCode(o.Code) == norm {
					found = append(found, g.id)
				}
			}
		}
	}
	switch len(found) {
	case 0:
		return uuid.Nil, unsure("наблюдателя с таким кодом нет")
	case 1:
		return found[0], nil
	}
	// Python взял бы первую игру своего списка, а порядок у него не задан.
	return uuid.Nil, unsure("код наблюдателя у нескольких игр")
}

// observerWorld — всё, из чего собирается взгляд наблюдателя: inner глазами get_inner.
type observerWorld struct {
	st        *initState
	obs       *observer
	heroes    map[uuid.UUID]innerCharacter
	heroList  []innerCharacter
	npcs      map[uuid.UUID]npcOut
	items     map[uuid.UUID]itemOut
	locations []innerLocation
	factories []factoryOut
	audio     map[uuid.UUID]audioTrackOut
	merge     bool
}

func (s *Server) observerWorldOf(ctx context.Context, code string) (*observerWorld, string, error) {
	sid, err := s.observerSession(ctx, code)
	if err != nil {
		return nil, "", err
	}
	w, err := s.loadLive(ctx, sid)
	switch {
	case err != nil:
		return nil, "", err
	case w == nil:
		return nil, "", unsure("нет документа стола")
	case w.launched == nil:
		return nil, "", unsure("старая игра без запущенного сценария")
	case w.docLists || !w.scenesStored:
		return nil, "", unsure("списки стола ещё в документе")
	}
	st, err := s.initState(ctx, w)
	if err != nil {
		return nil, sid.String(), err
	}
	ow := &observerWorld{st: st, heroes: map[uuid.UUID]innerCharacter{}, npcs: map[uuid.UUID]npcOut{},
		items: map[uuid.UUID]itemOut{}, audio: map[uuid.UUID]audioTrackOut{}}
	observers, err := s.loadObservers(ctx, w)
	if err != nil {
		return nil, sid.String(), unsure("наблюдатели: %v", err)
	}
	// build_observer_init ищет наблюдателя по коду как есть, без _norm_code.
	for i := range observers {
		if observers[i].Code == code {
			ow.obs = &observers[i]
			break
		}
	}
	if ow.obs == nil {
		// У Python здесь AttributeError: оболочка не уходит.
		return nil, sid.String(), unsure("код совпал только после нормализации")
	}
	var settings struct {
		Merge bool `json:"merge_scenes_for_players"`
	}
	if json.Unmarshal(st.settings, &settings) != nil {
		return nil, sid.String(), unsure("настройки стола")
	}
	ow.merge = settings.Merge

	p := &projector{s: s, w: w, master: true}
	for _, id := range w.ids["player_character"] {
		body, err := p.found(ctx, objKey{"player_character", id})
		if err != nil {
			return nil, sid.String(), err
		}
		c := body.(innerCharacter)
		ow.heroes[id] = c
		ow.heroList = append(ow.heroList, c)
	}
	for _, id := range w.ids["npc"] {
		body, err := p.found(ctx, objKey{"npc", id})
		if err != nil {
			return nil, sid.String(), err
		}
		ow.npcs[id] = body.(npcOut)
	}
	for _, id := range w.ids["game_item"] {
		body, err := p.found(ctx, objKey{"game_item", id})
		if err != nil {
			return nil, sid.String(), err
		}
		ow.items[id] = body.(itemOut)
	}
	if ow.locations, err = p.allLocations(ctx); err != nil {
		return nil, sid.String(), err
	}
	if ow.factories, err = s.initFactories(ctx, w.scenario); err != nil {
		return nil, sid.String(), err
	}
	tracks, err := s.initAudio(ctx, w.scenario)
	if err != nil {
		return nil, sid.String(), err
	}
	for _, t := range tracks {
		ow.audio[t.ID] = t
	}
	return ow, sid.String(), nil
}

// observerInit — build_observer_init.
func (s *Server) observerInit(ctx context.Context, code string) ([]byte, string, error) {
	ow, sid, err := s.observerWorldOf(ctx, code)
	if err != nil {
		return nil, sid, err
	}
	meta, err := s.sessionMeta(ctx, ow.st)
	if err != nil {
		return nil, sid, err
	}
	// GameSession наблюдателя собирается без полей кампании; audio_queue модель отбрасывает.
	null := json.RawMessage("null")
	for _, k := range []string{"campaign_id", "campaign_step_index", "campaign_name", "campaign_total_steps"} {
		meta = meta.with(k, null)
	}
	location, err := ow.pickLocation()
	if err != nil {
		return nil, sid, err
	}
	locations, err := ow.enrichedLocations()
	if err != nil {
		return nil, sid, err
	}
	scenes, err := ow.scenes()
	if err != nil {
		return nil, sid, err
	}
	heroes := []any{}
	for _, c := range ow.heroList {
		heroes = append(heroes, c)
	}
	out := map[string]any{
		"msg_type":   "observer_init",
		"session":    meta,
		"location":   location,
		"characters": heroes,
		"players":    ow.st.playersRaw,
		"locations":  locations,
		"scenes":     scenes,
		// Python очередь в оболочку не кладёт, а плеер оставляет по умолчанию.
		"audio_queue":      []any{},
		"audio_player":     defaultPlayer(),
		"presented_entity": ow.presented(),
	}
	raw, err := json.Marshal(out)
	return raw, sid, err
}

// observerFields — OBSERVER_ALWAYS_FIELDS.
var observerFields = map[string]bool{"locations": true, "scenes": true, "observers": true, "players": true,
	"characters": true, "settings": true, "audio_queue": true, "presented_entity": true}

// observerUpdate — build_observer_update: вид наблюдателя пересобирается, только если поля его касаются.
func (s *Server) observerUpdate(ctx context.Context, code string, fields []string) ([]byte, string, error) {
	ow, sid, err := s.observerWorldOf(ctx, code)
	if err != nil {
		return nil, sid, err
	}
	seen := []string{}
	affects, presented := false, false
	for _, f := range fields {
		if !observerFields[f] {
			continue
		}
		seen = append(seen, f)
		switch f {
		case "observers", "scenes", "locations":
			affects = true
		case "presented_entity":
			presented = true
		}
	}
	out := map[string]any{"msg_type": "observer_update", "fields": seen, "location": []any{}, "locations": []any{},
		"scenes": []any{}, "audio_queue": []any{}, "audio_player": defaultPlayer(), "presented_entity": nil}
	if affects {
		// В пакет локация попадает присваиванием, без проверки модели: pydantic пишет её InnerLocation как есть.
		out["location"] = []any{}
		if l := ow.pickInner(); l != nil {
			body, err := innerLocationRaw(*l)
			if err != nil {
				return nil, sid, err
			}
			out["location"] = []any{body}
		}
		if out["locations"], err = ow.enrichedLocations(); err != nil {
			return nil, sid, err
		}
		if out["scenes"], err = ow.scenes(); err != nil {
			return nil, sid, err
		}
		if out["audio_queue"], err = ow.playing(); err != nil {
			return nil, sid, err
		}
	}
	if presented {
		out["presented_entity"] = ow.presented()
	}
	raw, err := json.Marshal(out)
	return raw, sid, err
}

// innerLocationRaw — InnerLocation так, как его пишет model_dump: у экспозиций только SceneExposureInner.
func innerLocationRaw(l innerLocation) (map[string]any, error) {
	tree, err := toTree(l)
	if err != nil {
		return nil, err
	}
	body := asMap(tree)
	exposures := []any{}
	for _, e := range asList(body["scene_exposures"]) {
		x := asMap(e)
		exposures = append(exposures, map[string]any{"id": x["id"], "name": x["name"], "tags": x["tags"],
			"order_num": x["order_num"], "location_id": x["location_id"], "story_beat_id": x["story_beat_id"],
			"obstacles": x["obstacles"]})
	}
	body["scene_exposures"] = exposures
	return body, nil
}

// playing — _audio_for_observer: играющий трек очереди, если музыка у наблюдателя.
func (ow *observerWorld) playing() ([]any, error) {
	var settings struct {
		Mode string `json:"audio_mode"`
	}
	if json.Unmarshal(ow.st.settings, &settings) != nil {
		return nil, unsure("настройки стола")
	}
	if settings.Mode != "observer" {
		return []any{}, nil
	}
	player, err := convOr(mAudioPlayer, ow.st.doc["audio_player"], "{}")
	if err != nil {
		return nil, unsure("плеер: %v", err)
	}
	var p struct {
		Current *string `json:"current_entry_id"`
		Playing bool    `json:"playing"`
	}
	if json.Unmarshal(player, &p) != nil {
		return nil, unsure("плеер")
	}
	if p.Current == nil || *p.Current == "" || !p.Playing {
		return []any{}, nil
	}
	id, err := uuid.Parse(*p.Current)
	if err != nil {
		return nil, unsure("плеер: id трека")
	}
	// Очередь в пакет попадает присваиванием: запись идёт так, как её прочёл документ стола.
	if body := ow.st.w.find("audio_queue", id); body != nil {
		return []any{body}, nil
	}
	return []any{}, nil
}

func defaultPlayer() map[string]any {
	return map[string]any{"current_entry_id": nil, "playing": false, "volume": 1.0, "position_sec": 0.0,
		"position_at": nil, "via": "web"}
}

// presented — _presented_entity_for_observer: показ виден, только если наблюдатель смотрит ту сцену.
func (ow *observerWorld) presented() any {
	raw := ow.st.presented
	if ow.obs.SceneID == nil || len(raw) == 0 || rawIsNull(raw) {
		return nil
	}
	var pe struct {
		SceneID *string `json:"scene_id"`
	}
	if json.Unmarshal(raw, &pe) != nil || pe.SceneID == nil || *pe.SceneID != ow.obs.SceneID.String() {
		return nil
	}
	return raw
}

func (ow *observerWorld) location(id *uuid.UUID) *innerLocation {
	if id == nil {
		return nil
	}
	for i := range ow.locations {
		if ow.locations[i].ID == *id {
			return &ow.locations[i]
		}
	}
	return nil
}

func (ow *observerWorld) scene(id *uuid.UUID) map[string]any {
	if id == nil {
		return nil
	}
	for _, sc := range ow.st.scenes {
		if sid := uidOf(sc["id"]); sid != nil && *sid == *id {
			return sc
		}
	}
	return nil
}

// pickInner — _pick_observer_location: своя локация наблюдателя, иначе локация его сцены.
func (ow *observerWorld) pickInner() *innerLocation {
	if ow.obs.LocationID != nil {
		return ow.location(ow.obs.LocationID)
	}
	if sc := ow.scene(ow.obs.SceneID); sc != nil {
		return ow.location(uidOf(sc["location_id"]))
	}
	return nil
}

// pickLocation — локация наблюдателя в оболочке: конструктор приводит её к Location.
func (ow *observerWorld) pickLocation() ([]any, error) {
	l := ow.pickInner()
	if l == nil {
		return []any{}, nil
	}
	body, err := ow.locationOut(*l, false)
	if err != nil {
		return nil, err
	}
	return []any{body}, nil
}

func (ow *observerWorld) enrichedLocations() ([]any, error) {
	out := []any{}
	for _, l := range ow.locations {
		body, err := ow.locationOut(l, true)
		if err != nil {
			return nil, err
		}
		out = append(out, body)
	}
	return out, nil
}

// locationOut — LocationOut из InnerLocation. enriched — _enrich_location: в заготовках сцен
// объекты целиком; иначе (Location сцены и наблюдателя) — только препятствия, и есть data.
func (ow *observerWorld) locationOut(l innerLocation, enriched bool) (map[string]any, error) {
	tree, err := toTree(l)
	if err != nil {
		return nil, err
	}
	body := asMap(tree)
	for _, k := range []string{"card_version", "source_entity_id", "parent_location_name", "map_type", "image_map_path"} {
		body[k] = nil
	}
	body["extra_images"] = []any{}
	exposures := []any{}
	for _, e := range l.SceneExposures {
		x, err := ow.exposureOut(e, enriched)
		if err != nil {
			return nil, err
		}
		exposures = append(exposures, x)
	}
	body["scene_exposures"] = exposures
	if !enriched {
		body["data"] = map[string]any{}
	}
	return body, nil
}

// exposureOut — SceneExposureOut из InnerSceneExposure (_enrich_scene_exposure, если enriched).
func (ow *observerWorld) exposureOut(e innerExposure, enriched bool) (map[string]any, error) {
	obstacles, err := toTree(orEmpty(e.Obstacles))
	if err != nil {
		return nil, err
	}
	out := map[string]any{"id": e.ID, "name": e.Name, "tags": e.Tags, "order_num": e.OrderNum,
		"location_id": e.LocationID, "story_beat_id": e.StoryBeatID, "obstacles": obstacles}
	items, npcs, tplNPCs, tplItems, audio := []any{}, []any{}, []any{}, []any{}, []any{}
	if enriched {
		for _, id := range e.ItemIDs {
			if it, ok := ow.items[id]; ok {
				items = append(items, map[string]any{"name": it.Name, "tags": it.Tags,
					"description_for_master": it.DescriptionForMaster, "description_for_players": it.DescriptionForPlayers,
					"icon_url": it.IconURL, "img_url": it.ImgURL, "quest_html_mark": it.QuestHTMLMark, "id": it.ID})
			}
		}
		for _, id := range e.NPCIDs {
			if n, ok := ow.npcs[id]; ok {
				npcs = append(npcs, map[string]any{"name": n.Name, "tags": n.Tags,
					"description_for_master": n.DescriptionForMaster, "description_for_players": n.DescriptionForPlayers,
					"icon_url": n.IconURL, "img_url": n.ImgURL, "id": n.ID})
			}
		}
		for _, id := range e.TemplateNPCIDs {
			for _, f := range ow.factories {
				i := slices.IndexFunc(f.NPCs, func(n npcOut) bool { return n.ID == id })
				if i < 0 {
					continue
				}
				n := f.NPCs[i]
				tplNPCs = append(tplNPCs, map[string]any{"template_npc": map[string]any{"name": n.Name, "tags": n.Tags,
					"description_for_master": n.DescriptionForMaster, "description_for_players": n.DescriptionForPlayers,
					"icon_url": n.IconURL, "img_url": n.ImgURL, "id": n.ID, "exposure_names": []any{}}, "qty": 1})
				break
			}
		}
		for _, id := range e.TemplateItemIDs {
			for _, f := range ow.factories {
				i := slices.IndexFunc(f.Items, func(it itemOut) bool { return it.ID == id })
				if i < 0 {
					continue
				}
				it := f.Items[i]
				tplItems = append(tplItems, map[string]any{"template_item": map[string]any{"name": it.Name, "tags": it.Tags,
					"description_for_master": it.DescriptionForMaster, "description_for_players": it.DescriptionForPlayers,
					"icon_url": it.IconURL, "img_url": it.ImgURL, "quest_html_mark": it.QuestHTMLMark, "id": it.ID,
					"owner": nil, "exposure_names": []any{}}, "qty": 1})
				break
			}
		}
		for _, a := range e.AudioLinks {
			track, ok := ow.audio[a.AudioTrackID]
			if !ok {
				// ExposureAudioLinkOut требует трек: у Python оболочка упала бы.
				return nil, unsure("трек экспозиции не в списке музыки")
			}
			track.Presets = nil
			audio = append(audio, map[string]any{"audio_track_id": a.AudioTrackID, "volume": a.Volume, "loop": a.Loop,
				"fade_in": a.FadeIn, "fade_out": a.FadeOut, "order_num": a.OrderNum, "preset_id": a.PresetID,
				"preset": nil, "audio_track": track})
		}
	}
	out["items"], out["npcs"], out["template_npc_links"], out["template_item_links"], out["audio_tracks"] =
		items, npcs, tplNPCs, tplItems, audio
	return out, nil
}

// sceneKeys — поля Scene, которые берутся из SceneInner как есть.
var sceneKeys = []string{"id", "name", "data", "shown_canvas_id", "player_canvas", "parent_scene_id", "expanded",
	"in_top_row", "show_parent_scene_map", "merge_subscenes", "sublocation_of_scene_id", "datetime"}

// scenes — _build_scene_objects без человека: наблюдатель видит свою сцену (или все, если стол
// объединяет сцены) как игрок без карты «видел» — закрытая сторона пуста, скрытое срезано.
func (ow *observerWorld) scenes() ([]any, error) {
	out := []any{}
	for _, sc := range ow.st.scenes {
		id := uidOf(sc["id"])
		if !ow.merge && (id == nil || ow.obs.SceneID == nil || *id != *ow.obs.SceneID) {
			continue
		}
		body, err := ow.sceneOut(sc)
		if err != nil {
			return nil, err
		}
		out = append(out, body)
	}
	return out, nil
}

func hasHidden(tags any) bool {
	return slices.ContainsFunc(asList(tags), func(t any) bool { return t == "hidden" })
}

func (ow *observerWorld) sceneOut(sc map[string]any) (map[string]any, error) {
	if len(asList(sc["canvases"])) > 0 {
		return nil, unsure("холсты сцены у наблюдателя")
	}
	if sc["show_parent_scene_map"] == true && sc["parent_scene_id"] != nil {
		return nil, unsure("карта родительской сцены у наблюдателя")
	}
	actions, ok := asMap(sc["available_actions_by_role"])["player"]
	if !ok {
		return nil, unsure("у сцены нет кнопок игрока")
	}
	body := map[string]any{}
	for _, k := range sceneKeys {
		body[k] = sc[k]
	}
	body["available_actions"] = actions
	body["canvases"] = []any{}
	body["parent_scene_location"] = nil
	body["location"] = nil
	if l := ow.location(uidOf(sc["location_id"])); l != nil {
		loc, err := ow.locationOut(*l, false)
		if err != nil {
			return nil, err
		}
		body["location"] = loc
	}
	heroes := []any{}
	for _, cid := range uidList(sc["character_ids"]) {
		c, ok := ow.heroes[cid]
		if !ok {
			continue
		}
		tree, err := toTree(c)
		if err != nil {
			return nil, err
		}
		hero := asMap(tree)
		delete(hero, "player")
		heroes = append(heroes, hero)
	}
	body["characters"] = heroes
	public, err := ow.sideOut(asMap(sc["public"]))
	if err != nil {
		return nil, err
	}
	body["public"] = public
	body["private"] = map[string]any{"npcs": []any{}, "items": []any{}, "obstacles": []any{}}
	containers := []any{}
	for _, b := range asList(sc["containers"]) {
		bucket := copyMap(asMap(b))
		bucket["private"] = map[string]any{"npc_ids": []any{}, "item_ids": []any{}, "obstacle_ids": []any{}, "obstacles": []any{}}
		containers = append(containers, bucket)
	}
	body["containers"] = containers
	return body, nil
}

// sideOut — _build_elements открытой стороны: объекты целиком, со скрытыми — без них.
func (ow *observerWorld) sideOut(side map[string]any) (map[string]any, error) {
	npcs, items, obstacles := []any{}, []any{}, []any{}
	for _, id := range uidList(side["npc_ids"]) {
		n, ok := ow.npcs[id]
		if !ok || slices.Contains(n.Tags, "hidden") {
			continue
		}
		tree, err := toTree(n)
		if err != nil {
			return nil, err
		}
		npcs = append(npcs, tree)
	}
	for _, id := range uidList(side["item_ids"]) {
		it, ok := ow.items[id]
		if !ok {
			if ow.ownedItem(id) {
				return nil, unsure("предмет сцены лежит у владельца")
			}
			continue
		}
		if slices.Contains(it.Tags, "hidden") {
			continue
		}
		tree, err := toTree(it)
		if err != nil {
			return nil, err
		}
		items = append(items, tree)
	}
	for _, o := range asList(side["obstacles"]) {
		if !hasHidden(asMap(o)["tags"]) {
			obstacles = append(obstacles, o)
		}
	}
	return map[string]any{"npcs": npcs, "items": items, "obstacles": obstacles}, nil
}

func (ow *observerWorld) ownedItem(id uuid.UUID) bool {
	for _, c := range ow.heroList {
		if slices.ContainsFunc(c.OwnedItems, func(it itemOut) bool { return it.ID == id }) {
			return true
		}
	}
	for _, n := range ow.npcs {
		if slices.ContainsFunc(n.OwnedItems, func(it itemOut) bool { return it.ID == id }) {
			return true
		}
	}
	return false
}
