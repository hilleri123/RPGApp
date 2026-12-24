package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// session_update — пакет после действия: поля стола, которые не ходят журналом (уведомления,
// игроки, настройки, плеер, рассылки, ответы, время, показ, рисунки, счётчики, «видел»).
// Python строит его для каждого за столом. Пока пакеты шлёт он, Go собирает тот же пакет для тех
// же полей и сверяет, как оболочку session_init.

func isSessionUpdate(raw []byte) bool {
	head := raw[:min(len(raw), 64)]
	return bytes.Contains(head, []byte(`"msg_type":"session_update"`)) ||
		bytes.Contains(head, []byte(`"msg_type": "session_update"`))
}

func (s *Server) shadowSessionUpdate(ctx context.Context, pipe *sessionPipe, seq int, python []byte) {
	session, user := pipe.session, pipe.user.ID
	var head struct {
		Role   string   `json:"role"`
		Fields []string `json:"fields"`
	}
	if json.Unmarshal(python, &head) != nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	built, err := s.sessionUpdate(ctx, session, user, head.Role, head.Fields)
	s.shadowVerdict(pipe.trail, seq, "session_update", session, head.Role, head.Fields, built, err, python)
}

// masterUpdateFields — поля MasterSessionUpdate, которые не ходят журналом: их и сверяем.
var masterUpdateFields = map[string]bool{
	"notifications": true, "observers": true, "players": true, "settings": true, "audio": true,
	"audio_player": true, "dispatches": true, "message_replies": true, "timeline": true,
	"presented_entity": true, "data_revealed_entities": true, "map_overlays": true, "counters": true,
}

var playerUpdateFields = map[string]bool{
	"settings": true, "notifications": true, "audio_player": true, "dispatches": true,
	"message_replies": true, "players": true, "self_player": true, "presented_entity": true,
	"player_seen": true, "map_overlays": true, "npcs": true, "items": true,
}

func (s *Server) sessionUpdate(ctx context.Context, session string, user uuid.UUID, role string, fields []string) ([]byte, error) {
	st, master, err := s.tableFor(ctx, session, user, role)
	if err != nil {
		return nil, err
	}
	if len(fields) == 0 {
		return nil, unsure("пакет без полей")
	}
	known := playerUpdateFields
	if master {
		known = masterUpdateFields
	}
	for _, f := range fields {
		if !known[f] {
			return nil, unsure("поле %q", f)
		}
	}
	msg := ordered{}.set("msg_type", "session_update").set("role", role).set("fields", fields)
	if master {
		for _, f := range fields {
			if f == "audio" { // в модели пакета мастера такого поля нет
				continue
			}
			v, err := s.masterPart(ctx, st, f)
			if err != nil {
				return nil, err
			}
			msg = msg.with(f, v)
		}
		return json.Marshal(msg)
	}
	// npcs и items Python дописывает сам, когда меняются рисунки: без map_overlays их тут не бывает.
	if (slices.Contains(fields, "npcs") || slices.Contains(fields, "items")) && !slices.Contains(fields, "map_overlays") {
		return nil, unsure("npcs без map_overlays")
	}
	for _, f := range fields {
		v, err := s.playerPart(ctx, st, user, f)
		if err != nil {
			return nil, err
		}
		msg = msg.with(f, v)
	}
	raw, err := json.Marshal(msg)
	if err != nil {
		return nil, err
	}
	return hidePrivateRaw(raw), nil
}

// playerEntities — _player_payload_npcs и _player_payload_items: что игрок видел или видит сейчас
// открытым в своих сценах, копия заготовки — один раз, характеристики — если открыты.
func (s *Server) playerEntities(ctx context.Context, st *initState, user uuid.UUID, field string) (json.RawMessage, error) {
	w := st.w
	var party []string
	if id := st.doc["party_id"]; !rawIsNull(id) {
		var tags *string
		err := s.DB.QueryRow(ctx, `SELECT filter_tags::text FROM scenario_party WHERE id = $1`, rawText(id)).Scan(&tags)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
		if tags != nil {
			var list []any
			if json.Unmarshal([]byte(*tags), &list) != nil {
				return nil, unsure("теги партии")
			}
			for _, t := range list {
				switch v := t.(type) {
				case string:
					if v != "" {
						party = append(party, v)
					}
				case nil:
				default:
					return nil, unsure("тег партии не строка")
				}
			}
		}
	}
	visible := map[string]bool{}
	rows, err := s.DB.Query(ctx, `SELECT entity_id FROM player_seen WHERE launched_scenario_id = $1 AND user_id = $2`,
		*w.launched, user)
	if err != nil {
		return nil, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		visible[id.String()] = true
	}
	for _, sc := range st.scenes {
		if !st.sceneHas(sc, user.String()) {
			continue
		}
		public := asMap(sc["public"])
		for _, key := range []string{"npc_ids", "item_ids"} {
			for _, v := range asList(public[key]) {
				if id := uidOf(v); id != nil {
					visible[id.String()] = true
				}
			}
		}
	}
	if len(party) > 0 {
		if visible, err = s.partyVisible(ctx, w, visible, party); err != nil {
			return nil, err
		}
	}
	kind := map[string]string{"npcs": "npc", "items": "game_item"}[field]
	full, err := s.fullAccess(ctx, w, user)
	if err != nil {
		return nil, err
	}
	p := &projector{s: s, w: w, user: user, full: full, own: w.charactersOf(user)}
	out := []any{}
	taken := map[string]bool{}
	for _, id := range w.ids[kind] {
		body, err := p.body(ctx, objKey{kind, id})
		if err != nil {
			return nil, err
		}
		m := asMap(body)
		if m == nil {
			continue
		}
		key := id.String()
		copied := uidOf(m["copied_from"])
		if !visible[key] && (copied == nil || !visible[copied.String()]) {
			continue
		}
		if copied != nil {
			key = copied.String()
		}
		if taken[key] {
			continue
		}
		taken[key] = true
		out = append(out, m)
	}
	return json.Marshal(out)
}

type taggedEntity struct {
	id, copied string
	tags       []string
}

// partyVisible — фильтр партии из _player_visible_entity_ids: НПС, предмет или локация с тегами
// party: видны, только если партия игры их называет. Объект ищется по id или по заготовке.
func (s *Server) partyVisible(ctx context.Context, w *liveWorld, ids map[string]bool, party []string) (map[string]bool, error) {
	load := func(table, kind string, copied bool) ([]taggedEntity, error) {
		column := "NULL::uuid"
		if copied {
			column = "copied_from"
		}
		rows, err := s.DB.Query(ctx, `SELECT id, `+column+`, tags::text FROM `+table+` WHERE id = ANY($1)`, w.ids[kind])
		if err != nil {
			return nil, err
		}
		byID := map[uuid.UUID]taggedEntity{}
		for rows.Next() {
			var id uuid.UUID
			var from *uuid.UUID
			var tags *string
			if err := rows.Scan(&id, &from, &tags); err != nil {
				rows.Close()
				return nil, err
			}
			e := taggedEntity{id: id.String()}
			if from != nil {
				e.copied = from.String()
			}
			if tags != nil {
				var list []any
				_ = json.Unmarshal([]byte(*tags), &list)
				for _, t := range list {
					if t, ok := t.(string); ok && t != "" {
						e.tags = append(e.tags, t)
					}
				}
			}
			byID[id] = e
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
		out := []taggedEntity{}
		for _, id := range w.ids[kind] {
			if e, ok := byID[id]; ok {
				out = append(out, e)
			}
		}
		return out, nil
	}
	npcs, err := load("npc", "npc", true)
	if err != nil {
		return nil, err
	}
	items, err := load("game_item", "game_item", true)
	if err != nil {
		return nil, err
	}
	locations, err := load("location", "location", false)
	if err != nil {
		return nil, err
	}
	forParty := func(tags []string) bool {
		own := []string{}
		for _, t := range tags {
			if strings.HasPrefix(t, "party:") {
				own = append(own, t)
			}
		}
		if len(own) == 0 {
			return true
		}
		for _, t := range own {
			if slices.Contains(party, t) {
				return true
			}
		}
		return false
	}
	find := func(list []taggedEntity, id string, copied bool) *taggedEntity {
		for i := range list {
			if list[i].id == id || copied && list[i].copied != "" && list[i].copied == id {
				return &list[i]
			}
		}
		return nil
	}
	out := map[string]bool{}
	for id := range ids {
		e := find(npcs, id, true)
		if e == nil {
			e = find(items, id, true)
		}
		if e == nil {
			e = find(locations, id, false)
		}
		if e == nil || forParty(e.tags) {
			out[id] = true
		}
	}
	return out, nil
}
