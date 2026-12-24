package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// session_init — первое, что получает клиент по сокету сессии: оболочка стола (роль, игроки,
// настройки, плеер, уведомления, рассылки). Тела объектов он потом берёт GET /visible.
//
// Python по-прежнему шлёт свою оболочку, но клиенту уходит та, что собрал Go, а расхождение с
// Python идёт в журнал. Чего Go не может собрать без сомнений (старая игра без подхода, документ
// стола не по модели, шаблоны с предметами), он и не собирает: клиент получает сообщение Python.

// shellOf — сборка Go для оболочки или пакета Python: роль и поля берутся из него.
func (s *Server) shellOf(ctx context.Context, pipe *sessionPipe, python []byte, init bool) (string, []string, []byte, error) {
	var head struct {
		Role   string   `json:"role"`
		Fields []string `json:"fields"`
	}
	if json.Unmarshal(python, &head) != nil {
		return "", nil, nil, unsure("сообщение Python не разобрано")
	}
	if init {
		built, err := s.sessionInit(ctx, pipe.session, pipe.user.ID, head.Role)
		return head.Role, nil, built, err
	}
	built, err := s.sessionUpdate(ctx, pipe.session, pipe.user.ID, head.Role, head.Fields)
	return head.Role, head.Fields, built, err
}

func (s *Server) shellVerdict(ctx context.Context, pipe *sessionPipe, seq int, python []byte, init bool) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	role, fields, built, err := s.shellOf(ctx, pipe, python, init)
	s.shadowVerdict(pipe.trail, seq, shellKind(init), pipe.session, role, fields, "python", built, err, python)
}

func shellKind(init bool) string {
	if init {
		return "session_init"
	}
	return "session_update"
}

// shellFor — что получит клиент вместо оболочки или пакета Python: сообщение Go, если он его собрал,
// иначе сообщение Python. Сверка с Python по-прежнему идёт в журнал. PythonShell возвращает старый путь:
// клиенту — Python, Go только сверяет.
func (s *Server) shellFor(ctx context.Context, pipe *sessionPipe, python []byte, init bool) []byte {
	seq := pipe.trail.push(python)
	if s.PythonShell {
		go s.shellVerdict(ctx, pipe, seq, python, init)
		return python
	}
	built, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	role, fields, ours, err := s.shellOf(built, pipe, python, init)
	sent := "go"
	if err != nil {
		sent = "python"
	}
	go s.shadowVerdict(pipe.trail, seq, shellKind(init), pipe.session, role, fields, sent, ours, err, python)
	if err != nil {
		return python
	}
	return ours
}

// shadowVerdict — итог сверки в журнал: совпал, собрал не то или не взялся.
// sent — чьё сообщение получил клиент: go или python.
func (s *Server) shadowVerdict(trail *shadowTrail, seq int, kind, session, role string, fields []string, sent string,
	built []byte, err error, python []byte) {
	if err != nil {
		s.Log.Info(kind+": Go не взялся, клиенту ушёл ответ Python", "session", session, "sent", sent,
			"role", role, "fields", fields, "reason", err.Error())
		return
	}
	var ours, theirs any
	if json.Unmarshal(built, &ours) != nil || json.Unmarshal(python, &theirs) != nil {
		return
	}
	unorderedSeen(ours)
	unorderedSeen(theirs)
	if where := firstDiff(ours, theirs, ""); where != "" {
		o, _ := ours.(map[string]any)
		p, _ := theirs.(map[string]any)
		if o != nil && p != nil && trail != nil {
			keys := differentKeys(o, p)
			time.Sleep(trailWait)
			if trail.laterMatch(seq, o, keys) {
				s.Log.Info(kind+": Go прочёл стол позже Python и совпал со следующим пакетом", "session", session, "sent", sent,
					"role", role, "fields", fields, "where", where)
				return
			}
		}
		s.Log.Warn(kind+": Go собрал не то, что Python", "session", session, "sent", sent, "role", role, "fields", fields,
			"where", where)
		return
	}
	s.Log.Info(kind+": Go совпал с Python", "session", session, "sent", sent, "role", role, "fields", fields)
}

// unorderedSeen — player_seen обе стороны читают без ORDER BY: порядок строк не определён, и клиенту
// он не нужен. Сверяется список, упорядоченный по объекту.
func unorderedSeen(msg any) {
	list, ok := asMap(msg)["player_seen"].([]any)
	if !ok {
		return
	}
	key := func(v any) string {
		m := asMap(v)
		kind, _ := m["entity_type"].(string)
		id, _ := m["entity_id"].(string)
		return kind + "/" + id
	}
	sort.SliceStable(list, func(i, j int) bool { return key(list[i]) < key(list[j]) })
}

// firstDiff — путь к первому различию двух разобранных JSON; "" — одинаковы.
func firstDiff(a, b any, path string) string {
	switch x := a.(type) {
	case map[string]any:
		y, ok := b.(map[string]any)
		if !ok {
			return path + " (вид)"
		}
		keys := make([]string, 0, len(x)+len(y))
		for k := range x {
			keys = append(keys, k)
		}
		for k := range y {
			if _, ok := x[k]; !ok {
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
		for _, k := range keys {
			va, okA := x[k]
			vb, okB := y[k]
			if okA != okB {
				return path + "." + k + " (нет с одной стороны)"
			}
			if d := firstDiff(va, vb, path+"."+k); d != "" {
				return d
			}
		}
		return ""
	case []any:
		y, ok := b.([]any)
		if !ok {
			return path + " (вид)"
		}
		if len(x) != len(y) {
			return fmt.Sprintf("%s (длина %d и %d)", path, len(x), len(y))
		}
		for i := range x {
			if d := firstDiff(x[i], y[i], fmt.Sprintf("%s[%d]", path, i)); d != "" {
				return d
			}
		}
		return ""
	}
	if !reflect.DeepEqual(a, b) {
		return path
	}
	return ""
}

func unsure(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{errUnsure}, args...)...)
}

func rawText(raw json.RawMessage) string {
	var s string
	_ = json.Unmarshal(raw, &s)
	return s
}

func rawItems(raw json.RawMessage) []json.RawMessage {
	var out []json.RawMessage
	_ = json.Unmarshal(raw, &out)
	return out
}

func rawIsNull(raw json.RawMessage) bool {
	return raw == nil || string(raw) == "null"
}

// convOr — значение документа по модели; нет ключа — умолчание поля.
func convOr(t pyType, raw json.RawMessage, def string) (json.RawMessage, error) {
	if raw == nil {
		raw = json.RawMessage(def)
	}
	return t.conv(raw)
}

// initPlayer — игрок из документа уже по модели PlayerWithCharacter.
type initPlayer struct {
	body      ordered
	user      string
	character string
}

// initState — то, что Python берёт из get_inner(): документ стола по моделям и рабочие строки.
type initState struct {
	w             *liveWorld
	doc           map[string]json.RawMessage
	players       []initPlayer
	playersRaw    json.RawMessage
	notifications []json.RawMessage
	dispatches    []ordered // по модели SessionDispatch
	dispatchRaw   []json.RawMessage
	replies       []ordered
	presented     json.RawMessage
	scenes        []map[string]any
	settings      json.RawMessage
}

func (s *Server) sessionInit(ctx context.Context, session string, user uuid.UUID, role string) ([]byte, error) {
	st, master, err := s.tableFor(ctx, session, user, role)
	if err != nil {
		return nil, err
	}
	if master {
		return s.masterInit(ctx, st)
	}
	return s.playerInit(ctx, st, user)
}

// tableFor — стол глазами человека: мир, документ по моделям и мастер ли он.
func (s *Server) tableFor(ctx context.Context, session string, user uuid.UUID, role string) (*initState, bool, error) {
	sid, err := uuid.Parse(session)
	if err != nil || len(session) != 36 {
		return nil, false, unsure("id сессии")
	}
	w, err := s.loadLive(ctx, sid)
	if err != nil {
		return nil, false, err
	}
	switch {
	case w == nil:
		return nil, false, unsure("нет документа стола")
	case w.launched == nil:
		return nil, false, unsure("старая игра без запущенного сценария")
	case w.docLists || !w.scenesStored:
		return nil, false, unsure("списки стола ещё в документе")
	}
	master := w.master == user
	switch {
	case role == "master" && !master, role == "player" && (master || !w.isPlayer(user)),
		role != "master" && role != "player":
		return nil, false, unsure("роль %q", role)
	}
	st, err := s.initState(ctx, w)
	return st, master, err
}

func (s *Server) initState(ctx context.Context, w *liveWorld) (*initState, error) {
	text, err := s.Redis.Do(ctx, "JSON.GET", sessionKey(w.session, w.launched)).Text()
	if err != nil {
		return nil, err
	}
	st := &initState{w: w, scenes: w.scenes}
	if err := json.Unmarshal([]byte(text), &st.doc); err != nil || st.doc == nil {
		return nil, unsure("документ стола не объект")
	}
	if st.doc["players"] == nil {
		return nil, unsure("в документе нет игроков")
	}
	if st.playersRaw, err = listOf(mPlayerWithHero).conv(st.doc["players"]); err != nil {
		return nil, unsure("игроки: %v", err)
	}
	for _, raw := range rawItems(st.playersRaw) {
		body := parseOrderedRaw(raw)
		user := parseOrderedRaw(body.get("user"))
		st.players = append(st.players, initPlayer{body: body, user: rawText(user.get("id")),
			character: rawText(body.get("character_id"))})
	}
	notes, err := convOr(listOf(mNoteShown), st.doc["notifications"], "[]")
	if err != nil {
		return nil, unsure("уведомления: %v", err)
	}
	st.notifications = rawItems(notes)
	if raw := st.doc["dispatches"]; raw != nil && jsonKind(raw) != '[' {
		return nil, unsure("рассылки не список")
	}
	for _, raw := range rawItems(st.doc["dispatches"]) {
		c, err := compact(raw)
		if err != nil {
			return nil, err
		}
		st.dispatchRaw = append(st.dispatchRaw, c)
		d, err := mDispatch.conv(raw)
		if err != nil {
			return nil, unsure("рассылка: %v", err)
		}
		st.dispatches = append(st.dispatches, parseOrderedRaw(d))
	}
	if raw := st.doc["message_replies"]; raw != nil && jsonKind(raw) != '[' {
		return nil, unsure("ответы не список")
	}
	for _, raw := range rawItems(st.doc["message_replies"]) {
		r, err := mReply.conv(raw)
		if err != nil {
			return nil, unsure("ответ: %v", err)
		}
		st.replies = append(st.replies, parseOrderedRaw(r))
	}
	if st.presented, err = convOr(optOf(mPresented), st.doc["presented_entity"], "null"); err != nil {
		return nil, unsure("показ: %v", err)
	}
	if st.settings, err = convOr(mSettings, st.doc["settings"], "{}"); err != nil {
		return nil, unsure("настройки: %v", err)
	}
	return st, nil
}

// sessionMeta — _build_session_meta. Имя и правила берутся из сценария: get_inner кладёт поля
// сценария поверх документа.
func (s *Server) sessionMeta(ctx context.Context, st *initState) (ordered, error) {
	var name, rule string
	err := s.DB.QueryRow(ctx, `SELECT name, rule_id_str FROM scenario WHERE id = $1`, st.w.scenario).Scan(&name, &rule)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, unsure("нет сценария")
	}
	if err != nil {
		return nil, err
	}
	meta := ordered{}
	scenario, err := tUUID.conv(st.doc["scenario_id"])
	if err != nil {
		return nil, unsure("scenario_id")
	}
	meta = meta.with("scenario_id", scenario).set("rule_id_str", rule).set("name", name)
	if st.doc["created_at"] == nil {
		return nil, unsure("нет created_at")
	}
	created, err := optOf(tTime).conv(st.doc["created_at"])
	if err != nil {
		return nil, unsure("created_at")
	}
	if st.doc["master"] == nil {
		return nil, unsure("нет мастера")
	}
	masterUser, err := mUser.conv(st.doc["master"])
	if err != nil {
		return nil, unsure("мастер: %v", err)
	}
	meta = meta.with("created_at", created).with("master", masterUser).with("players", st.playersRaw)
	for _, f := range []struct {
		key string
		t   pyType
	}{{"campaign_id", optOf(tUUID)}, {"campaign_step_index", optOf(tInt)}, {"campaign_name", optOf(tStr)},
		{"campaign_total_steps", optOf(tInt)}} {
		v, err := convOr(f.t, st.doc[f.key], "null")
		if err != nil {
			return nil, unsure("%s", f.key)
		}
		meta = meta.with(f.key, v)
	}
	id, err := tUUID.conv(st.doc["id"])
	if err != nil {
		return nil, unsure("id")
	}
	null := json.RawMessage("null")
	return meta.with("launched_scenario_id", null).with("party_id", null).with("approach_kind", null).
		with("id", id).with("scenes", json.RawMessage("[]")), nil
}

func (s *Server) initTimeline(st *initState) (ordered, error) {
	raw, err := convOr(mTimelineInner, st.doc["timeline"], "{}")
	if err != nil {
		return nil, unsure("время игры: %v", err)
	}
	t := parseOrderedRaw(raw)
	return ordered{}.with("scenario_started_at", t.get("scenario_started_at")).
		with("current_time", t.get("current_time")).with("scene_times", json.RawMessage("[]")).
		with("events", t.get("events")), nil
}

func (s *Server) initOverlays(ctx context.Context, st *initState) ([]json.RawMessage, error) {
	rows, err := s.sessionObjects(ctx, st.w.session, "session_map_overlay", "0")
	if err != nil {
		return nil, err
	}
	out := []json.RawMessage{}
	for _, body := range rows {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		o, err := mMapOverlay.conv(raw)
		if err != nil {
			return nil, unsure("рисунок карты: %v", err)
		}
		out = append(out, o)
	}
	return out, nil
}

// revealedData — get_revealed_data_entities: чьи характеристики открыты хоть кому-то.
func (s *Server) revealedData(ctx context.Context, launched uuid.UUID) ([]ordered, error) {
	rows, err := s.DB.Query(ctx, `SELECT DISTINCT player_seen.entity_type, player_seen.entity_id FROM player_seen
		WHERE player_seen.launched_scenario_id = $1 AND player_seen.data_access = $2`, launched, "full")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ordered{}
	seen := map[string]bool{}
	for rows.Next() {
		var kind string
		var id uuid.UUID
		if err := rows.Scan(&kind, &id); err != nil {
			return nil, err
		}
		if key := kind + "/" + id.String(); !seen[key] {
			seen[key] = true
			out = append(out, ordered{}.set("entity_type", kind).set("entity_id", id).set("data_access", "full"))
		}
	}
	return out, rows.Err()
}

// playerSeen — get_player_seen: что игрок уже видел и сколько ему открыто.
func (s *Server) playerSeen(ctx context.Context, launched, user uuid.UUID) ([]ordered, map[string]bool, error) {
	rows, err := s.DB.Query(ctx, `SELECT entity_type, entity_id, data_access FROM player_seen
		WHERE launched_scenario_id = $1 AND user_id = $2`, launched, user)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	out := []ordered{}
	full := map[string]bool{}
	for rows.Next() {
		var kind string
		var id uuid.UUID
		var access *string
		if err := rows.Scan(&kind, &id, &access); err != nil {
			return nil, nil, err
		}
		level := "none"
		if access != nil && (*access == "full" || *access == "none") {
			level = *access
		}
		if level == "full" {
			full[kind+"/"+id.String()] = true
		}
		out = append(out, ordered{}.set("entity_type", kind).set("entity_id", id).set("data_access", level))
	}
	return out, full, rows.Err()
}

func (s *Server) initCounters(ctx context.Context, scenario uuid.UUID) ([]counterOut, error) {
	rows, err := s.DB.Query(ctx, `SELECT `+counterColumns+` FROM counter WHERE scenario_id = $1 ORDER BY ctid`, scenario)
	if err != nil {
		return nil, err
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (counterOut, error) { return scanCounter(r) })
	for i := range list {
		list[i].CardVersion = nil
	}
	if list == nil {
		list = []counterOut{}
	}
	return list, err
}

// initAudio — _collect_audio_tracks: треки заготовок сцен по одному разу, сперва у локаций,
// потом у сюжетных точек.
func (s *Server) initAudio(ctx context.Context, scenario uuid.UUID) ([]audioTrackOut, error) {
	out := []audioTrackOut{}
	seen := map[uuid.UUID]bool{}
	for _, owner := range []struct{ table, column string }{{"location", "location_id"}, {"story_beat", "story_beat_id"}} {
		rows, err := s.DB.Query(ctx, `SELECT id FROM `+owner.table+` WHERE scenario_id = $1 ORDER BY ctid`, scenario)
		if err != nil {
			return nil, err
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
		if err != nil {
			return nil, err
		}
		exposures, err := exposuresOf(ctx, s.DB, owner.column, ids)
		if err != nil {
			return nil, err
		}
		for _, id := range ids {
			for _, e := range exposures[id] {
				for _, link := range e.AudioTracks {
					t := link.AudioTrack
					if seen[t.ID] {
						continue
					}
					seen[t.ID] = true
					t.Presets = nil
					out = append(out, t)
				}
			}
		}
	}
	return out, nil
}

type factoryOut struct {
	Characters []innerCharacter `json:"characters"`
	NPCs       []npcOut         `json:"npcs"`
	Items      []itemOut        `json:"items"`
}

// initFactories — build_factories_payload_for_scenario: включённые наборы шаблонов по порядку.
// Шаблоны с предметами и контейнерами Python собирает из своих связей — их Go не берёт.
func (s *Server) initFactories(ctx context.Context, scenario uuid.UUID) ([]factoryOut, error) {
	rows, err := s.DB.Query(ctx, `SELECT l.pack_id FROM scenario_entity_pack_link l JOIN entity_pack p ON p.id = l.pack_id
		WHERE l.scenario_id = $1 AND l.enabled IS true ORDER BY l.order_num ASC`, scenario)
	if err != nil {
		return nil, err
	}
	packs, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return nil, err
	}
	out := []factoryOut{}
	for _, pack := range packs {
		f := factoryOut{Characters: []innerCharacter{}, NPCs: []npcOut{}, Items: []itemOut{}}
		members := map[string][]uuid.UUID{}
		rows, err := s.DB.Query(ctx, `SELECT entity_kind, entity_id FROM entity_pack_member WHERE pack_id = $1`, pack)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var kind string
			var id uuid.UUID
			if err := rows.Scan(&kind, &id); err != nil {
				rows.Close()
				return nil, err
			}
			members[kind] = append(members[kind], id)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
		order := func(table string, ids []uuid.UUID) ([]uuid.UUID, error) {
			if len(ids) == 0 {
				return nil, nil
			}
			rows, err := s.DB.Query(ctx, `SELECT `+table+`.id FROM `+table+` WHERE `+table+`.id = ANY($1)`, ids)
			if err != nil {
				return nil, err
			}
			return pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
		}
		heroes, err := order("player_character", members["player_character"])
		if err != nil {
			return nil, err
		}
		for _, id := range heroes {
			c, err := s.characterIn(ctx, s.DB, "id = $2", id, id, missing)
			if err != nil {
				return nil, err
			}
			if len(c.Containers) > 0 || len(c.OwnedItems) > 0 {
				return nil, unsure("шаблон персонажа с предметами")
			}
			c.CardVersion, c.LocationID = nil, nil
			f.Characters = append(f.Characters, innerCharacter{characterOut: c})
		}
		npcs, err := order("npc", members["npc"])
		if err != nil {
			return nil, err
		}
		for _, id := range npcs {
			n, err := s.npcIn(ctx, s.DB, "id = $2", id, id, missing)
			if err != nil {
				return nil, err
			}
			if len(n.Containers) > 0 || len(n.OwnedItems) > 0 {
				return nil, unsure("шаблон НПС с предметами")
			}
			n.CardVersion = nil
			f.NPCs = append(f.NPCs, n)
		}
		items, err := order("game_item", members["game_item"])
		if err != nil {
			return nil, err
		}
		for _, id := range items {
			it, err := s.itemIn(ctx, s.DB, "id = $2", id, id, missing)
			if err != nil {
				return nil, err
			}
			var inside bool
			if err := s.DB.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM item_ownership WHERE owner_item_id = $1)`, id).
				Scan(&inside); err != nil {
				return nil, err
			}
			if inside {
				return nil, unsure("шаблон предмета с предметами")
			}
			it.CardVersion = nil
			f.Items = append(f.Items, it)
		}
		out = append(out, f)
	}
	return out, nil
}

// masterPart — поле оболочки или пакета мастеру, как build_master_init и build_master_update.
func (s *Server) masterPart(ctx context.Context, st *initState, field string) (json.RawMessage, error) {
	w := st.w
	switch field {
	case "factories":
		v, err := s.initFactories(ctx, w.scenario)
		return mustJSON(v), err
	case "counters":
		v, err := s.initCounters(ctx, w.scenario)
		return mustJSON(v), err
	case "map_overlays":
		v, err := s.initOverlays(ctx, st)
		return mustJSON(v), err
	case "observers":
		v, err := convOr(listOf(mObserver), st.doc["observers"], "[]")
		if err != nil {
			return nil, unsure("наблюдатели: %v", err)
		}
		return v, nil
	case "audio":
		v, err := s.initAudio(ctx, w.scenario)
		return mustJSON(v), err
	case "session":
		v, err := s.sessionMeta(ctx, st)
		return mustJSON(v), err
	case "timeline":
		v, err := s.initTimeline(st)
		return mustJSON(v), err
	case "audio_player":
		v, err := convOr(mAudioPlayer, st.doc["audio_player"], "{}")
		if err != nil {
			return nil, unsure("плеер: %v", err)
		}
		return v, nil
	case "data_revealed_entities":
		v, err := s.revealedData(ctx, *w.launched)
		return mustJSON(v), err
	case "message_replies":
		replies := []ordered{}
		for _, r := range st.replies {
			if rawIsNull(r.get("deleted_at")) {
				replies = append(replies, r)
			}
		}
		return mustJSON(replies), nil
	case "dispatches":
		return mustJSON(orEmptyRaw(st.dispatchRaw)), nil
	case "notifications":
		return mustJSON(orEmptyRaw(st.notifications)), nil
	case "players":
		return st.playersRaw, nil
	case "settings":
		return st.settings, nil
	case "presented_entity":
		return st.presented, nil
	}
	return nil, unsure("поле %q", field)
}

var (
	emptyList = json.RawMessage("[]")
	nullValue = json.RawMessage("null")
)

func (s *Server) masterInit(ctx context.Context, st *initState) ([]byte, error) {
	msg := ordered{}.set("msg_type", "session_init").set("role", "master")
	for _, f := range []string{"locations", "story_beats", "factories", "notes", "counters", "items", "characters",
		"npcs", "scenes", "map_overlays", "dispatches", "message_replies", "notifications", "logs", "actions",
		"observers", "players", "settings", "audio", "session", "timeline", "audio_queue", "audio_player",
		"presented_entity", "data_revealed_entities"} {
		switch f {
		case "locations", "story_beats", "notes", "items", "characters", "npcs", "scenes", "logs", "audio_queue":
			msg = msg.with(f, emptyList)
		case "actions":
			msg = msg.with(f, nullValue)
		default:
			v, err := s.masterPart(ctx, st, f)
			if err != nil {
				return nil, err
			}
			msg = msg.with(f, v)
		}
	}
	return json.Marshal(msg)
}

func orEmptyRaw(list []json.RawMessage) []json.RawMessage {
	if list == nil {
		return []json.RawMessage{}
	}
	return list
}

// sceneHas — у игрока есть персонаж в сцене: character_id игрока среди character_ids сцены.
func (st *initState) sceneHas(scene map[string]any, user string) bool {
	ids := map[string]bool{}
	for _, c := range asList(scene["character_ids"]) {
		if id := uidOf(c); id != nil {
			ids[id.String()] = true
		}
	}
	for _, p := range st.players {
		if p.user == user && p.character != "" && ids[p.character] {
			return true
		}
	}
	return false
}

// playerScenes — _player_inner_scenes: свои сцены и семьи слитых, а то и все.
func (st *initState) playerScenes(user string) ([]map[string]any, error) {
	merge := parseOrderedRaw(st.settings).get("merge_scenes_for_players")
	if string(merge) == "true" {
		return st.scenes, nil
	}
	own := map[uuid.UUID]bool{}
	for _, sc := range st.scenes {
		id := uidOf(sc["id"])
		if id == nil {
			return nil, unsure("сцена без id")
		}
		if st.sceneHas(sc, user) {
			own[*id] = true
		}
	}
	family := mergedFamily(st.scenes, own)
	out := []map[string]any{}
	for _, sc := range st.scenes {
		if id := uidOf(sc["id"]); own[*id] || family[*id] {
			out = append(out, sc)
		}
	}
	return out, nil
}

// canSee — _user_can_see_note для игрока.
func (st *initState) canSee(user string, note string) bool {
	if id, err := uuid.Parse(note); err == nil && st.w.has("note", id) {
		owner := st.w.master.String()
		if o := st.w.noteOwner[id]; o != nil {
			owner = o.String()
		}
		if owner == user {
			return true
		}
	}
	for _, d := range st.dispatches {
		if rawText(parseOrderedRaw(d.get("note")).get("id")) != note || !rawIsNull(d.get("revoked_at")) {
			continue
		}
		if dispatchFor(d, user) {
			return true
		}
	}
	return false
}

// dispatchFor — рассылка адресована игроку: он её отправил, она всем или ему.
func dispatchFor(d ordered, user string) bool {
	if rawText(d.get("sender_id")) == user {
		return true
	}
	var recipients []string
	_ = json.Unmarshal(d.get("recipient_user_ids"), &recipients)
	return len(recipients) == 0 || slices.Contains(recipients, user)
}

// playerPart — поле оболочки или пакета игроку, как build_player_init и build_player_update.
func (s *Server) playerPart(ctx context.Context, st *initState, userID uuid.UUID, field string) (json.RawMessage, error) {
	w, user := st.w, userID.String()
	switch field {
	case "map_overlays":
		scenes, err := st.playerScenes(user)
		if err != nil {
			return nil, err
		}
		allowed := map[string]bool{}
		for _, sc := range scenes {
			for _, c := range asList(sc["canvases"]) {
				for _, m := range asList(asMap(c)["mask_ids"]) {
					if id := uidOf(m); id != nil {
						allowed[id.String()] = true
					}
				}
			}
		}
		overlays, err := s.initOverlays(ctx, st)
		if err != nil {
			return nil, err
		}
		mine := []json.RawMessage{}
		for _, o := range overlays {
			if allowed[rawText(parseOrderedRaw(o).get("id"))] {
				mine = append(mine, o)
			}
		}
		return mustJSON(mine), nil
	case "dispatches":
		active := map[string]bool{}
		for _, p := range st.players {
			if p.user != "" {
				active[p.user] = true
			}
		}
		dispatches := []ordered{}
		for _, d := range st.dispatches {
			if rawText(d.get("sender_role")) == "player" && !active[rawText(d.get("sender_id"))] {
				continue
			}
			if !rawIsNull(d.get("revoked_at")) {
				continue
			}
			if dispatchFor(d, user) {
				dispatches = append(dispatches, d)
			}
		}
		return mustJSON(dispatches), nil
	case "message_replies":
		replies := []ordered{}
		for _, r := range st.replies {
			if rawIsNull(r.get("deleted_at")) && st.canSee(user, rawText(r.get("note_id"))) {
				replies = append(replies, r)
			}
		}
		return mustJSON(replies), nil
	case "notifications":
		notifications := []json.RawMessage{}
		for _, n := range st.notifications {
			var recipients []string
			_ = json.Unmarshal(parseOrderedRaw(n).get("recipients"), &recipients)
			if slices.Contains(recipients, user) {
				notifications = append(notifications, n)
			}
		}
		return mustJSON(notifications), nil
	case "players", "self_player":
		players := []json.RawMessage{}
		self := nullValue
		for _, p := range st.players {
			if p.user != user {
				players = append(players, mustJSON(p.body.with("character", nullValue)))
				continue
			}
			rec, err := s.ownRecord(ctx, w, p)
			if err != nil {
				return nil, err
			}
			players = append(players, rec)
			if string(self) == "null" {
				self = rec
			}
		}
		if field == "self_player" {
			return self, nil
		}
		return mustJSON(players), nil
	case "player_seen":
		seen, _, err := s.playerSeen(ctx, *w.launched, userID)
		return mustJSON(seen), err
	case "presented_entity":
		if rawIsNull(st.presented) {
			return nullValue, nil
		}
		scene := rawText(parseOrderedRaw(st.presented).get("scene_id"))
		for _, sc := range st.scenes {
			if id := uidOf(sc["id"]); id != nil && id.String() == scene {
				if st.sceneHas(sc, user) {
					return st.presented, nil
				}
				break
			}
		}
		return nullValue, nil
	case "npcs", "items":
		return s.playerEntities(ctx, st, userID, field)
	case "session", "settings", "audio_player":
		return s.masterPart(ctx, st, field)
	}
	return nil, unsure("поле %q", field)
}

func (s *Server) playerInit(ctx context.Context, st *initState, userID uuid.UUID) ([]byte, error) {
	msg := ordered{}.set("msg_type", "session_init").set("role", "player")
	for _, f := range []string{"locations", "characters", "npcs", "items", "scenes", "map_overlays", "dispatches",
		"notes", "message_replies", "notifications", "logs", "actions", "players", "session", "self_player",
		"settings", "audio_queue", "audio_player", "player_seen", "presented_entity"} {
		switch f {
		case "locations", "characters", "npcs", "items", "scenes", "notes", "logs", "audio_queue":
			msg = msg.with(f, emptyList)
		case "actions":
			msg = msg.with(f, nullValue)
		default:
			v, err := s.playerPart(ctx, st, userID, f)
			if err != nil {
				return nil, err
			}
			msg = msg.with(f, v)
		}
	}
	raw, err := json.Marshal(msg)
	if err != nil {
		return nil, err
	}
	return hidePrivateRaw(raw), nil
}

// ownRecord — _enrich_player_record со своим персонажем целиком: персонаж сценария вместо
// копии из документа, теги — пометки мастера — пустые.
func (s *Server) ownRecord(ctx context.Context, w *liveWorld, p initPlayer) (json.RawMessage, error) {
	id, err := uuid.Parse(p.character)
	if p.character == "" || err != nil || !w.has("player_character", id) {
		return mustJSON(p.body), nil
	}
	c, err := s.characterIn(ctx, s.DB, inScenarioHero, w.scenario, id, missing)
	if errors.Is(err, missing) {
		return mustJSON(p.body), nil
	}
	if err != nil {
		return nil, err
	}
	hero := parseOrderedRaw(mustJSON(innerCharacterOf(c))).with("tags", json.RawMessage("[]"))
	return mustJSON(p.body.with("character", mustJSON(hero)).set("character_id", id)), nil
}
