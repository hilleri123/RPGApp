package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/gorilla/websocket"
	"net/http"
	"sort"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Тела объектов идущей игры — GET /session/{id}/visible и /objects (routes/websocket/session.py,
// services/object_bodies.py). Сокет присылает только версии, тела клиент дочитывает здесь.

func (s *Server) visibleRoutes(mux *http.ServeMux) {
	// /session/ws/{id} пересекается с /session/{id}/visible на /session/ws/visible: у Python
	// сокет и обычный запрос — разные маршруты, поэтому и здесь их различает рукопожатие.
	mux.HandleFunc("GET /session/{session_id}/{what}", func(w http.ResponseWriter, r *http.Request) {
		what := r.PathValue("what")
		switch {
		case r.PathValue("session_id") == "ws" && websocket.IsWebSocketUpgrade(r):
			r.SetPathValue("session_id", what)
			s.sessionSocket(w, r)
		case what == "visible":
			s.getVisible(w, r)
		case what == "theme":
			s.getSessionTheme(w, r)
		case what == "objects":
			s.getObjects(w, r)
		default:
			s.notFound(w, r)
		}
	})
}

type objectOut struct {
	ObjectType string `json:"object_type"`
	ObjectID   string `json:"object_id"`
	Body       any    `json:"body"`
}

// sessionMember — человек за этим столом: мастер или игрок. Зона видимости переживает кик,
// поэтому без проверки убранный игрок дочитывал бы тела по старой зоне.
func (s *Server) sessionMember(w http.ResponseWriter, r *http.Request) (*liveWorld, uuid.UUID, bool, error) {
	user, err := s.Who(w, r)
	if err != nil {
		return nil, uuid.Nil, false, err
	}
	id, err := PathID(r, "session_id")
	if err != nil {
		return nil, uuid.Nil, false, err
	}
	world, err := s.loadLive(r.Context(), id)
	if err != nil {
		return nil, uuid.Nil, false, err
	}
	if world == nil {
		return nil, uuid.Nil, false, failure{status: http.StatusNotFound, detail: "session not found"}
	}
	master := world.master == user.ID
	if !master && !world.isPlayer(user.ID) {
		return nil, uuid.Nil, false, failure{status: http.StatusForbidden, detail: "not a session member"}
	}
	return world, user.ID, master, nil
}

type themeOut struct {
	Theme *string `json:"theme"`
}

// getSessionTheme — тема стола для мастера и игроков: GET /session/{id}/theme.
func (s *Server) getSessionTheme(w http.ResponseWriter, r *http.Request) {
	world, _, _, err := s.sessionMember(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	s.answerTheme(w, r, world.session)
}

func (s *Server) answerTheme(w http.ResponseWriter, r *http.Request, session uuid.UUID) {
	var out themeOut
	err := s.DB.QueryRow(r.Context(), `SELECT sc.theme FROM game_session g LEFT JOIN scenario sc ON sc.id = g.scenario_id
		WHERE g.id = $1`, session).Scan(&out.Theme)
	if errors.Is(err, pgx.ErrNoRows) {
		err = failure{status: http.StatusNotFound, detail: "session not found"}
	}
	s.answer(w, r, out, err)
}

func (s *Server) getObjects(w http.ResponseWriter, r *http.Request) {
	world, user, master, err := s.sessionMember(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	raw := ""
	if all := r.URL.Query()["ids"]; len(all) > 0 {
		raw = all[len(all)-1]
	}
	var pairs []objKey
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		kind, rest, ok := strings.Cut(part, ":")
		if !ok {
			continue
		}
		if id, ok := pyUUID(rest); ok {
			pairs = append(pairs, objKey{kind, id})
		}
	}
	if len(pairs) == 0 {
		s.answer(w, r, []objectOut{}, nil)
		return
	}
	if len(pairs) > 80 {
		pairs = pairs[:80]
	}
	out, err := s.project(r.Context(), world, user, master, pairs)
	s.answer(w, r, out, err)
}

func (s *Server) getVisible(w http.ResponseWriter, r *http.Request) {
	world, user, master, err := s.sessionMember(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	if err := s.rebuildZone(ctx, world, user, master); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	zone, err := s.zone(ctx, world.session, user)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	pairs := make([]objKey, 0, len(zone))
	for k := range zone {
		pairs = append(pairs, k)
	}
	out, err := s.project(ctx, world, user, master, pairs)
	s.answer(w, r, out, err)
}

// projector собирает тела для одного человека. Локации читаются один раз: они нужны и картам холстов.
type projector struct {
	s      *Server
	w      *liveWorld
	user   uuid.UUID
	master bool
	full   map[objKey]bool // игрок видит характеристики целиком (player_seen.data_access = full)
	own    map[uuid.UUID]bool

	locations []innerLocation
	located   bool
}

// project — project_objects: только то, что в зоне, в порядке списков сессии.
func (s *Server) project(ctx context.Context, world *liveWorld, user uuid.UUID, master bool, pairs []objKey) ([]objectOut, error) {
	p := &projector{s: s, w: world, user: user, master: master}
	zone, err := s.zone(ctx, world.session, user)
	if err != nil {
		return nil, err
	}
	scenes := map[string]bool{}
	for _, k := range pairs {
		if k.kind == "scene" {
			scenes[k.id.String()] = true
		}
	}
	if len(scenes) > 0 {
		if err := p.refreshScenes(ctx, scenes); err != nil {
			return nil, err
		}
	}
	if !master {
		if p.full, err = s.fullAccess(ctx, world, user); err != nil {
			return nil, err
		}
		p.own = world.charactersOf(user)
	}
	out := []objectOut{}
	for _, k := range world.inSessionOrder(pairs) {
		if k.kind != "gesture" && !zone[k] {
			continue
		}
		body, err := p.body(ctx, k)
		if err != nil {
			return nil, err
		}
		if body == nil {
			continue
		}
		out = append(out, objectOut{ObjectType: k.kind, ObjectID: k.id.String(), Body: body})
	}
	return out, nil
}

// inSessionOrder — _in_session_order: зона — множество, а вкладки сцен не должны переставляться.
func (w *liveWorld) inSessionOrder(pairs []objKey) []objKey {
	place := map[objKey]int{}
	kinds := map[string]bool{}
	for _, k := range pairs {
		kinds[k.kind] = true
	}
	for kind := range kinds {
		if _, ok := liveLists[kind]; !ok {
			continue
		}
		for i, id := range w.ids[kind] {
			place[objKey{kind, id}] = i
		}
	}
	last := len(place)
	at := func(k objKey) int {
		if i, ok := place[k]; ok {
			return i
		}
		return last
	}
	out := append([]objKey(nil), pairs...)
	sort.SliceStable(out, func(i, j int) bool {
		a, b := at(out[i]), at(out[j])
		if a != b {
			return a < b
		}
		return out[i].id.String() < out[j].id.String()
	})
	return out
}

// fullAccess — записи player_seen с открытыми характеристиками. У старых игр без подхода их нет.
func (s *Server) fullAccess(ctx context.Context, w *liveWorld, user uuid.UUID) (map[objKey]bool, error) {
	out := map[objKey]bool{}
	if w.launched == nil {
		return out, nil
	}
	rows, err := s.DB.Query(ctx, `SELECT entity_type, entity_id, coalesce(data_access, '') FROM player_seen
		WHERE launched_scenario_id = $1 AND user_id = $2`, *w.launched, user)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var k objKey
		var access string
		if err := rows.Scan(&k.kind, &k.id, &access); err != nil {
			return nil, err
		}
		out[k] = access == "full"
	}
	return out, rows.Err()
}

var missing = errors.New("объекта нет в игре")

func (p *projector) body(ctx context.Context, k objKey) (any, error) {
	switch k.kind {
	case "inventory":
		return p.inventory(ctx, k.id)
	case "wallet":
		return p.wallet(ctx, k.id)
	case "gesture":
		return p.gesture(ctx, k.id)
	}
	if _, ok := liveLists[k.kind]; !ok {
		return nil, nil
	}
	found, err := p.found(ctx, k)
	if errors.Is(err, missing) || err == nil && found == nil {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if p.master {
		return found, nil
	}
	tree, err := toTree(found)
	if err != nil {
		return nil, err
	}
	body := asMap(tree)
	if body == nil {
		return nil, nil
	}
	switch k.kind {
	case "player_character", "npc", "game_item", "location":
		switch {
		case k.kind == "player_character" && p.own[k.id]:
			// Свой персонаж открыт целиком, кроме тегов: это пометки мастера.
			body["tags"] = []any{}
		case k.kind == "location":
			body["tags"] = []any{}
		default:
			body["tags"] = playerTags(k.kind, body["tags"])
			canonical := k.id
			if copied := uidOf(body["copied_from"]); copied != nil {
				canonical = *copied
			}
			if !p.full[objKey{k.kind, canonical}] {
				body["data"] = map[string]any{}
			}
		}
	}
	body = asMap(hidePrivate(body))
	switch k.kind {
	case "scene":
		body = playerScene(body)
		canvases := []any{}
		for _, c := range asList(body["canvases"]) {
			canvas := copyMap(asMap(c))
			location, err := p.canvasLocation(ctx, canvas["location_id"])
			if err != nil {
				return nil, err
			}
			canvas["location"] = location
			canvases = append(canvases, canvas)
		}
		body["canvases"] = canvases
	case "action":
		delete(body, "scene")
		hideUnrolledDamage(body, p.user)
	}
	return body, nil
}

// found — объект из списка сессии, как его отдаёт мастеру _dump.
func (p *projector) found(ctx context.Context, k objKey) (any, error) {
	if _, ok := map[string]bool{"scene": true, "action": true, "log": true, "audio_queue": true}[k.kind]; ok {
		if body := p.w.find(k.kind, k.id); body != nil {
			return body, nil
		}
		return nil, missing
	}
	if !p.w.has(k.kind, k.id) {
		return nil, missing
	}
	db, scenario := p.s.DB, p.w.scenario
	switch k.kind {
	case "player_character":
		c, err := p.s.characterIn(ctx, db, inScenarioHero, scenario, k.id, missing)
		if err != nil {
			return nil, err
		}
		return innerCharacterOf(c), nil
	case "npc":
		n, err := p.s.npcIn(ctx, db, "scenario_id = $2", scenario, k.id, missing)
		n.CardVersion = nil
		return n, err
	case "game_item":
		it, err := p.s.itemIn(ctx, db, "scenario_id = $2", scenario, k.id, missing)
		it.CardVersion = nil
		return it, err
	case "note":
		n, err := p.s.note(ctx, db, scenario, k.id)
		if err != nil {
			return nil, missing
		}
		n.CardVersion = nil
		return n, nil
	case "obstacle":
		var o obstacleOut
		var data *string
		err := db.QueryRow(ctx, `SELECT id, name, tags, description_for_master, description_for_players, data::text
			FROM obstacle WHERE id = $1 AND scenario_id = $2`, k.id, scenario).
			Scan(&o.ID, &o.Name, &o.Tags, &o.DescriptionForMaster, &o.DescriptionForPlayers, &data)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, missing
		}
		o.Data = jsonObject(data)
		return o, err
	case "location":
		list, err := p.allLocations(ctx)
		if err != nil {
			return nil, err
		}
		for _, l := range list {
			if l.ID == k.id {
				return l, nil
			}
		}
		return nil, missing
	case "story_beat":
		return p.storyBeat(ctx, k.id)
	}
	return nil, missing
}

// ── тела, как их собирает get_inner ────────────────────────────────────────────

// innerCharacter — InnerCharacter из _convert_character: привязки и версии там не передаются, они пусты.
type innerCharacter struct {
	characterOut
	Player any `json:"player"`
}

func innerCharacterOf(c characterOut) innerCharacter {
	c.CardVersion, c.BoundUserID, c.ApplicationID, c.SourceEntityID, c.CopiedFrom = nil, nil, nil, nil, nil
	// _convert_character: tags or [], data or {}.
	if c.Tags == nil {
		c.Tags = []string{}
	}
	if c.Data == nil {
		c.Data = map[string]any{}
	}
	return innerCharacter{characterOut: c}
}

type innerAudioLink struct {
	AudioTrackID uuid.UUID  `json:"audio_track_id"`
	Volume       pyFloat    `json:"volume"`
	Loop         bool       `json:"loop"`
	FadeIn       pyFloat    `json:"fade_in"`
	FadeOut      pyFloat    `json:"fade_out"`
	OrderNum     int        `json:"order_num"`
	PresetID     *uuid.UUID `json:"preset_id"`
	PresetName   *string    `json:"preset_name"`
	StartSec     pyFloat    `json:"start_sec"`
	EndSec       *pyFloat   `json:"end_sec"`
}

// audioLinkInner — как _audio_link в Python: с заготовкой играет её кусок с её громкостью и кругом.
func audioLinkInner(a audioLinkOut) innerAudioLink {
	l := innerAudioLink{AudioTrackID: a.AudioTrackID, Volume: a.Volume, Loop: a.Loop, FadeIn: a.FadeIn,
		FadeOut: a.FadeOut, OrderNum: a.OrderNum}
	if p := a.Preset; p != nil {
		id, name := p.ID, p.Name
		l.Volume, l.Loop, l.FadeIn, l.FadeOut = p.Volume, p.Loop, p.FadeIn, p.FadeOut
		l.PresetID, l.PresetName, l.StartSec, l.EndSec = &id, &name, p.StartSec, p.EndSec
	}
	return l
}

// innerExposure — InnerSceneExposure: связи списками id, шаблоны повторены по количеству.
type innerExposure struct {
	ID              *uuid.UUID       `json:"id"`
	Name            string           `json:"name"`
	Tags            []string         `json:"tags"`
	OrderNum        int              `json:"order_num"`
	LocationID      *uuid.UUID       `json:"location_id"`
	StoryBeatID     *uuid.UUID       `json:"story_beat_id"`
	NPCIDs          []uuid.UUID      `json:"npc_ids"`
	ItemIDs         []uuid.UUID      `json:"item_ids"`
	TemplateNPCIDs  []uuid.UUID      `json:"template_npc_ids"`
	TemplateItemIDs []uuid.UUID      `json:"template_item_ids"`
	Obstacles       []obstacleOut    `json:"obstacles"`
	AudioIDs        []any            `json:"audio_ids"`
	AudioLinks      []innerAudioLink `json:"audio_links"`
}

func innerExposures(list []exposureOut) []innerExposure {
	out := []innerExposure{}
	for _, e := range list {
		x := innerExposure{ID: e.ID, Name: e.Name, Tags: e.Tags, OrderNum: e.OrderNum, LocationID: e.LocationID,
			StoryBeatID: e.StoryBeatID, NPCIDs: []uuid.UUID{}, ItemIDs: []uuid.UUID{}, TemplateNPCIDs: []uuid.UUID{},
			TemplateItemIDs: []uuid.UUID{}, Obstacles: orEmpty(e.Obstacles), AudioIDs: []any{}, AudioLinks: []innerAudioLink{}}
		if x.Tags == nil {
			x.Tags = []string{}
		}
		for _, n := range e.NPCs {
			x.NPCIDs = append(x.NPCIDs, n.ID)
		}
		for _, it := range e.Items {
			x.ItemIDs = append(x.ItemIDs, it.ID)
		}
		for _, l := range e.TemplateNPCLinks {
			for range max(l.Qty, 0) {
				x.TemplateNPCIDs = append(x.TemplateNPCIDs, l.TemplateNPC.ID)
			}
		}
		for _, l := range e.TemplateItemLinks {
			for range max(l.Qty, 0) {
				x.TemplateItemIDs = append(x.TemplateItemIDs, l.TemplateItem.ID)
			}
		}
		for _, a := range e.AudioTracks {
			x.AudioLinks = append(x.AudioLinks, audioLinkInner(a))
		}
		out = append(out, x)
	}
	return out
}

// innerLocation — InnerLocation: поля LocationBase, полигоны карты и заготовки сцен.
type innerLocation struct {
	ID                    uuid.UUID       `json:"id"`
	Name                  string          `json:"name"`
	Tags                  []string        `json:"tags"`
	DescriptionForMaster  *string         `json:"description_for_master"`
	DescriptionForPlayers *string         `json:"description_for_players"`
	ParentLocationID      *uuid.UUID      `json:"parent_location_id"`
	IsStart               *bool           `json:"is_start"`
	IconURL               *string         `json:"icon_url"`
	MapURL                *string         `json:"map_url"`
	MapWidth              *int            `json:"map_width"`
	MapHeight             *int            `json:"map_height"`
	ExcalidrawMapJSON     map[string]any  `json:"excalidraw_map_json"`
	MapGrid               map[string]any  `json:"map_grid"`
	MapObjects            []mapObjectOut  `json:"map_objects"`
	SceneExposures        []innerExposure `json:"scene_exposures"`
}

func (p *projector) allLocations(ctx context.Context) ([]innerLocation, error) {
	if p.located {
		return p.locations, nil
	}
	db := p.s.DB
	rows, err := db.Query(ctx, `SELECT id, name, tags, description_for_master, description_for_players, parent_location_id,
		is_start, icon_url, map_url, map_width, map_height, excalidraw_map_json::text, data::text
		FROM location WHERE scenario_id = $1 ORDER BY ctid`, p.w.scenario)
	if err != nil {
		return nil, err
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (innerLocation, error) {
		var l innerLocation
		var excalidraw, data *string
		err := r.Scan(&l.ID, &l.Name, &l.Tags, &l.DescriptionForMaster, &l.DescriptionForPlayers, &l.ParentLocationID,
			&l.IsStart, &l.IconURL, &l.MapURL, &l.MapWidth, &l.MapHeight, &excalidraw, &data)
		l.IconURL, l.MapURL = httpURL(l.IconURL), httpURL(l.MapURL)
		if excalidraw != nil {
			l.ExcalidrawMapJSON = jsonObject(excalidraw)
		}
		if grid, ok := jsonObject(data)["map_grid"].(map[string]any); ok {
			l.MapGrid = grid
		}
		return l, err
	})
	if err != nil {
		return nil, err
	}
	ids := make([]uuid.UUID, len(list))
	for i, l := range list {
		ids[i] = l.ID
	}
	polygons, err := mapObjectsOf(ctx, db, ids)
	if err != nil {
		return nil, err
	}
	exposures, err := exposuresOf(ctx, db, "location_id", ids)
	if err != nil {
		return nil, err
	}
	for i := range list {
		list[i].MapObjects = orEmpty(polygons[list[i].ID])
		list[i].SceneExposures = innerExposures(exposures[list[i].ID])
	}
	p.locations, p.located = list, true
	return list, nil
}

type innerStoryBeat struct {
	storyBeatBase
	SceneExposures []innerExposure `json:"scene_exposures"`
}

func (p *projector) storyBeat(ctx context.Context, id uuid.UUID) (any, error) {
	base, err := scanStoryBeat(p.s.DB.QueryRow(ctx, `SELECT `+storyBeatColumns+` FROM story_beat
		WHERE id = $1 AND scenario_id = $2`, id, p.w.scenario))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, missing
	}
	if err != nil {
		return nil, err
	}
	exposures, err := exposuresOf(ctx, p.s.DB, "story_beat_id", []uuid.UUID{id})
	return innerStoryBeat{storyBeatBase: base, SceneExposures: innerExposures(exposures[id])}, err
}

type inventoryItemBody struct {
	itemOut
	ItemID   string  `json:"item_id"`
	Qty      int     `json:"qty"`
	Equipped bool    `json:"equipped"`
	StackKey *string `json:"stack_key"`
}

type inventoryParticipant struct {
	Type string `json:"participant_type"`
	ID   string `json:"participant_id"`
}

type inventoryBody struct {
	ID            string                 `json:"id"`
	ScenarioID    *string                `json:"scenario_id"`
	Name          string                 `json:"name"`
	Data          map[string]any         `json:"data"`
	OwnerType     *string                `json:"owner_type"`
	OwnerID       *string                `json:"owner_id"`
	OpenToPlayers bool                   `json:"open_to_players"`
	IsDefault     bool                   `json:"is_default"`
	SortOrder     int                    `json:"sort_order"`
	Version       int                    `json:"version"`
	Items         []inventoryItemBody    `json:"items"`
	Participants  []inventoryParticipant `json:"participants"`
}

func uuidString(id *uuid.UUID) *string {
	if id == nil {
		return nil
	}
	s := id.String()
	return &s
}

// inventory — _inventory_body: контейнер со стопками и телами предметов.
func (p *projector) inventory(ctx context.Context, id uuid.UUID) (any, error) {
	db := p.s.DB
	var b inventoryBody
	var scenario, character, npc *uuid.UUID
	var name, data *string
	var sortOrder, version *int
	err := db.QueryRow(ctx, `SELECT scenario_id, name, data::text, character_id, npc_id, coalesce(open_to_players, false),
		coalesce(is_default, false), sort_order, version FROM inventory WHERE id = $1`, id).
		Scan(&scenario, &name, &data, &character, &npc, &b.OpenToPlayers, &b.IsDefault, &sortOrder, &version)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	b.ID, b.ScenarioID, b.Name, b.Data = id.String(), uuidString(scenario), orDefault(name, ""), jsonObject(data)
	if sortOrder != nil {
		b.SortOrder = *sortOrder
	}
	if version != nil {
		b.Version = *version
	}
	switch {
	case character != nil:
		t := "character"
		b.OwnerType, b.OwnerID = &t, uuidString(character)
	case npc != nil:
		t := "npc"
		b.OwnerType, b.OwnerID = &t, uuidString(npc)
	}
	rows, err := db.Query(ctx, `SELECT `+itemColumns+`, l.item_id, l.qty, l.equipped, l.stack_key FROM inventory_item l
		JOIN game_item ON game_item.id = l.item_id WHERE l.inventory_id = $1 ORDER BY l.id`, id)
	if err != nil {
		return nil, err
	}
	b.Items, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (inventoryItemBody, error) {
		var item uuid.UUID
		var qty *int
		var equipped *bool
		var stack *uuid.UUID
		it, err := scanItem(r, &item, &qty, &equipped, &stack)
		out := inventoryItemBody{itemOut: it.itemOut, ItemID: item.String(), Qty: 1, StackKey: uuidString(stack)}
		if qty != nil && *qty != 0 {
			out.Qty = *qty
		}
		out.Equipped = equipped != nil && *equipped
		if !p.master {
			empty := ""
			out.DescriptionForMaster = &empty
		}
		return out, err
	})
	if err != nil {
		return nil, err
	}
	b.Items = orEmpty(b.Items)
	rows, err = db.Query(ctx, `SELECT participant_type, participant_id FROM inventory_participant
		WHERE inventory_id = $1 ORDER BY ctid`, id)
	if err != nil {
		return nil, err
	}
	b.Participants, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (inventoryParticipant, error) {
		var x inventoryParticipant
		var who uuid.UUID
		err := r.Scan(&x.Type, &who)
		x.ID = who.String()
		return x, err
	})
	b.Participants = orEmpty(b.Participants)
	return b, err
}

func (p *projector) wallet(ctx context.Context, id uuid.UUID) (any, error) {
	var character *uuid.UUID
	err := p.s.DB.QueryRow(ctx, `SELECT character_id FROM wallet WHERE id = $1`, id).Scan(&character)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && character == nil {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return inTx(ctx, p.s, func(tx pgx.Tx) (walletOut, error) {
		return p.s.walletBody(ctx, tx, p.w.scenario, *character)
	})
}

func (p *projector) gesture(ctx context.Context, id uuid.UUID) (any, error) {
	var hash, ref, reason *string
	var version int
	err := p.s.DB.QueryRow(ctx, `SELECT seed_hash, image_ref, reason, version FROM roll_gesture WHERE id = $1`, id).
		Scan(&hash, &ref, &reason, &version)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var url *string
	if ref != nil && *ref != "" && p.s.Media != nil {
		u := p.s.Media.BaseURL + p.s.Media.URLPrefix + "/" + strings.TrimLeft(*ref, "/")
		url = &u
	}
	return map[string]any{"id": id.String(), "seed_hash": hash, "gesture_url": url, "reason": reason, "version": version}, nil
}

// ── что видит игрок ───────────────────────────────────────────────────────────

func toTree(v any) (any, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var out any
	err = decodeNumbers(raw, &out)
	return out, err
}

// playerTags — у НПС игроку остаются только теги, от которых зависит его вид: враг и мёртв.
func playerTags(kind string, tags any) []any {
	out := []any{}
	if kind != "npc" {
		return out
	}
	for _, t := range asList(tags) {
		if t == "enemy" || t == "dead" {
			out = append(out, t)
		}
	}
	return out
}

// hidePrivate — hide_private_fields: текст для мастера и контакты людей стираются и во вложенных объектах.
func hidePrivate(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for key, value := range x {
			switch key {
			case "description_for_master":
				out[key] = ""
			case "email", "telegram_id":
				out[key] = nil
			default:
				out[key] = hidePrivate(value)
			}
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, value := range x {
			out[i] = hidePrivate(value)
		}
		return out
	}
	return v
}

func emptySide() map[string]any {
	return map[string]any{"npc_ids": []any{}, "item_ids": []any{}, "obstacle_ids": []any{}, "obstacles": []any{}}
}

// playerSide — открытая сторона сцены: скрытые препятствия не видны, улики в них знает только мастер.
func playerSide(side map[string]any) map[string]any {
	out := copyMap(side)
	obstacles := []any{}
	for _, o := range asList(side["obstacles"]) {
		ob := asMap(o)
		if ob == nil {
			continue
		}
		hidden := false
		for _, t := range asList(ob["tags"]) {
			if t == "hidden" {
				hidden = true
			}
		}
		if !hidden {
			shown := copyMap(ob)
			shown["data"] = map[string]any{}
			obstacles = append(obstacles, shown)
		}
	}
	out["obstacles"] = obstacles
	return out
}

func sideOf(v any) map[string]any {
	if m := asMap(v); m != nil {
		return m
	}
	return map[string]any{}
}

// playerScene — _player_scene: закрытая сторона пуста, на холстах — персонажи и открытые объекты.
func playerScene(body map[string]any) map[string]any {
	out := copyMap(body)
	out["private"] = emptySide()
	out["public"] = playerSide(sideOf(out["public"]))
	public := map[string]bool{}
	sides := []map[string]any{sideOf(out["public"])}
	for _, b := range asList(out["containers"]) {
		sides = append(sides, sideOf(asMap(b)["public"]))
	}
	for _, side := range sides {
		for _, key := range []string{"npc_ids", "item_ids", "obstacle_ids"} {
			for _, id := range asList(side[key]) {
				public[fmt.Sprint(id)] = true
			}
		}
	}
	containers := []any{}
	for _, b := range asList(out["containers"]) {
		bucket := copyMap(asMap(b))
		bucket["private"] = emptySide()
		bucket["public"] = playerSide(sideOf(asMap(b)["public"]))
		containers = append(containers, bucket)
	}
	out["containers"] = containers
	canvases := []any{}
	for _, c := range asList(out["canvases"]) {
		shown := copyMap(asMap(c))
		tokens := []any{}
		for _, t := range asList(asMap(c)["tokens"]) {
			token := asMap(t)
			if token["entity_type"] == "character" || public[fmt.Sprint(token["entity_id"])] {
				tokens = append(tokens, token)
			}
		}
		shown["tokens"] = tokens
		canvases = append(canvases, shown)
	}
	out["canvases"] = canvases
	return out
}

// canvasLocation — canvas_map_location для игрока: без тегов и текста мастера, с полигонами прямых детей.
func (p *projector) canvasLocation(ctx context.Context, raw any) (any, error) {
	id := uidOf(raw)
	if id == nil {
		return nil, nil
	}
	list, err := p.allLocations(ctx)
	if err != nil {
		return nil, err
	}
	var loc *innerLocation
	for i := range list {
		if list[i].ID == *id {
			loc = &list[i]
			break
		}
	}
	if loc == nil {
		return nil, nil
	}
	shown := *loc
	shown.Tags = []string{}
	empty := ""
	shown.DescriptionForMaster = &empty
	polygons := append([]mapObjectOut{}, loc.MapObjects...)
	seen := map[uuid.UUID]bool{}
	for _, m := range polygons {
		seen[m.ID] = true
	}
	for _, child := range list {
		if child.ParentLocationID == nil || *child.ParentLocationID != loc.ID {
			continue
		}
		for _, m := range child.MapObjects {
			if seen[m.ID] {
				continue
			}
			seen[m.ID] = true
			if m.TargetLocationID == nil {
				target := child.ID
				m.TargetLocationID = &target
			}
			polygons = append(polygons, m)
		}
	}
	shown.MapObjects = polygons
	tree, err := toTree(shown)
	if err != nil {
		return nil, err
	}
	out := asMap(tree)
	delete(out, "scene_exposures")
	return out, nil
}

// hideUnrolledDamage — hide_unrolled_damage: чужую строку урона до броска видят только мастер, объявивший и бросающий.
func hideUnrolledDamage(action map[string]any, user uuid.UUID) {
	if key := action["actionKey"]; key != "perform_move" && key != "issue_changes" {
		return
	}
	stages := asMap(asMap(asMap(action["workflow"])["stageData"])["stages"])
	manifest := asMap(stages["perform_move.change_manifest"])
	if len(manifest) == 0 {
		return
	}
	me := user.String()
	lines := []any{}
	for _, l := range asList(manifest["lines"]) {
		line := asMap(l)
		payload := asMap(line["payload"])
		if line["kind"] != "damage" || truthy(payload["rolled"]) || payload["roller_user_id"] == me || payload["declared_by"] == me {
			lines = append(lines, l)
		}
	}
	manifest["lines"] = lines
}

// ── кнопки ходов в сцене ──────────────────────────────────────────────────────

var sceneRoles = []string{"gm", "player", "initiator"}

func noActions() map[string]any {
	out := map[string]any{}
	for _, role := range sceneRoles {
		out[role] = []any{}
	}
	return out
}

// refreshScenes — _refresh_scene_actions: без «Заявок на изменение» у мастера кнопки сцены считаются
// заново, только для этого ответа. Записывать их нельзя: запись подняла бы версию сцены, а журнал
// снова прислал бы её клиенту.
func (p *projector) refreshScenes(ctx context.Context, ids map[string]bool) error {
	for _, sc := range p.w.scenes {
		if !ids[idOf(sc)] {
			continue
		}
		fresh := false
		for _, a := range asList(asMap(sc["available_actions_by_role"])["gm"]) {
			if m := asMap(a); m != nil && truthy(m["key"]) && fmt.Sprint(m["key"]) == "issue_changes" {
				fresh = true
			}
		}
		if fresh {
			continue
		}
		offered, err := p.sceneActions(ctx, sc)
		if err != nil {
			return err
		}
		sc["available_actions_by_role"] = offered
	}
	return nil
}

func (p *projector) sceneActions(ctx context.Context, sc map[string]any) (any, error) {
	if _, ok := Systems[p.w.rule]; !ok {
		return noActions(), nil
	}
	scene, err := p.sceneContext(ctx, sc)
	if err != nil {
		return nil, err
	}
	var offered map[string]any
	if err := p.s.Rules.Glance(ctx, "/scene", map[string]any{"system": p.w.rule, "scene": scene}, &offered); err != nil {
		// Игра идёт дальше с прежними кнопками.
		if old := asMap(sc["available_actions_by_role"]); len(old) > 0 {
			return old, nil
		}
		return noActions(), nil
	}
	return offered, nil
}

// sceneContext — SceneContext: сцена с персонажами, открытыми НПС и предметами для правил.
func (p *projector) sceneContext(ctx context.Context, sc map[string]any) (map[string]any, error) {
	entity := func(k objKey) (map[string]any, error) {
		found, err := p.found(ctx, k)
		if errors.Is(err, missing) || err == nil && found == nil {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		tree, err := toTree(found)
		return asMap(tree), err
	}
	var location map[string]any
	if id := uidOf(sc["location_id"]); id != nil {
		loc, err := entity(objKey{"location", *id})
		if err != nil {
			return nil, err
		}
		if loc == nil {
			loc = map[string]any{"id": id.String(), "name": "(unknown)", "tags": []any{}}
		}
		if _, ok := loc["data"]; !ok {
			loc["data"] = map[string]any{}
		}
		location = loc
	}
	characters, npcs, items := []any{}, []any{}, []any{}
	for _, id := range uidList(sc["character_ids"]) {
		c, err := entity(objKey{"player_character", id})
		if err != nil {
			return nil, err
		}
		if c != nil {
			// Правила видят предметы только через контейнеры.
			delete(c, "owned_items")
			characters = append(characters, c)
		}
	}
	public := sideOf(sc["public"])
	for _, id := range uidList(public["npc_ids"]) {
		n, err := entity(objKey{"npc", id})
		if err != nil {
			return nil, err
		}
		if n != nil {
			delete(n, "owned_items")
			npcs = append(npcs, n)
		}
	}
	for _, id := range uidList(public["item_ids"]) {
		it, err := entity(objKey{"game_item", id})
		if err != nil {
			return nil, err
		}
		if it != nil {
			if _, ok := it["qty"]; !ok {
				it["qty"] = 1
			}
			if _, ok := it["equipped"]; !ok {
				it["equipped"] = false
			}
			items = append(items, it)
		}
	}
	data := asMap(sc["data"])
	if data == nil {
		data = map[string]any{}
	}
	return map[string]any{
		"id": sc["id"], "name": sc["name"], "data": data, "location": location,
		"characters": characters, "npcs": npcs, "items": items, "obstacles": listOrEmpty(public["obstacles"]),
	}, nil
}
