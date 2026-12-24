package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Вопросы экрана стола через сокет (routes/websocket/ws_rpc.py): поля карточки, её проверка
// и персонажи на замену. Ответ — rpc_result только этому сокету.

type rpcResult struct {
	MsgType   string  `json:"msg_type"`
	RequestID string  `json:"request_id"`
	OK        bool    `json:"ok"`
	Data      any     `json:"data"`
	Error     *string `json:"error"`
}

// sessionRPC — SessionWsRpcHandler.try_handle для сообщения с request_id.
func (s *Server) sessionRPC(ctx context.Context, pipe *sessionPipe, master bool, raw []byte) {
	var head struct {
		MsgType   any             `json:"msg_type"`
		RequestID json.RawMessage `json:"request_id"`
		Entity    any             `json:"entity"`
		Data      json.RawMessage `json:"data"`
		Tags      json.RawMessage `json:"tags"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	_ = dec.Decode(&head)
	var request string
	if json.Unmarshal(head.RequestID, &request) != nil {
		// RpcResult.request_id — строка: у Python ответ на другой id падает вместе с сокетом.
		s.Log.Warn("нет у Go: rpc с id не строкой", "session", pipe.session)
		return
	}
	reply := func(data any, err error) {
		out := rpcResult{MsgType: "rpc_result", RequestID: request, OK: err == nil, Data: data}
		if err != nil {
			text := err.Error()
			var f failure
			if errors.As(err, &f) {
				// str(HTTPException) у Starlette: «код: текст».
				text = fmt.Sprintf("%d: %s", f.status, f.detail)
			}
			out.Data, out.Error = nil, &text
		}
		body, _ := json.Marshal(out)
		_ = pipe.client.write(body)
	}
	kind, _ := head.MsgType.(string)
	switch kind {
	case "editor_config", "validate_entity", "list_replace_characters":
	default:
		reply(nil, fmt.Errorf("Unknown rpc msg_type=%s", pyStrOf(head.MsgType)))
		return
	}
	if kind == "list_replace_characters" {
		if master {
			reply(nil, errors.New("Only players can list replace characters"))
			return
		}
		options, err := s.replaceOptions(ctx, pipe)
		reply(map[string]any{"options": options}, err)
		return
	}
	entity := ""
	if anyTruthy(head.Entity) {
		entity = strings.ToLower(strings.TrimSpace(pyStrOf(head.Entity)))
	}
	switch entity {
	case "location", "character", "npc", "item", "obstacle", "scene":
	default:
		reply(nil, fmt.Errorf("Unsupported entity=%s", pyStrOf(head.Entity)))
		return
	}
	sid, err := uuid.Parse(pipe.session)
	if err != nil {
		reply(nil, err)
		return
	}
	w, err := s.loadLive(ctx, sid)
	if err != nil || w == nil {
		reply(nil, errors.New("scenario_id not found in session"))
		return
	}
	var rule *string
	err = s.DB.QueryRow(ctx, `SELECT rule_id_str FROM scenario WHERE id = $1`, w.scenario).Scan(&rule)
	if errors.Is(err, pgx.ErrNoRows) {
		reply(nil, failure{status: 404, detail: "Сценарий не найден"})
		return
	}
	if err != nil {
		reply(nil, err)
		return
	}
	system, err := checkedRule(rule)
	if err != nil {
		reply(nil, err)
		return
	}
	if kind == "editor_config" {
		config, err := s.ruleCard(ctx, system, "config", entity, nil)
		reply(map[string]any{"config": config}, err)
		return
	}
	sent := EntityPayload{Data: map[string]any{}, Tags: []string{}}
	// EntityPayload(data=raw.get("data") or {}, tags=raw.get("tags") or []).
	if len(head.Data) > 0 && !isNull(head.Data) {
		var v any
		_ = json.Unmarshal(head.Data, &v)
		if anyTruthy(v) {
			m, ok := v.(map[string]any)
			if !ok {
				reply(nil, errors.New("1 validation error for EntityPayload\ndata\n  Input should be a valid dictionary"))
				return
			}
			sent.Data = m
		}
	}
	if len(head.Tags) > 0 && !isNull(head.Tags) {
		var v any
		_ = json.Unmarshal(head.Tags, &v)
		if anyTruthy(v) {
			var tags []string
			if json.Unmarshal(head.Tags, &tags) != nil {
				reply(nil, errors.New("1 validation error for EntityPayload\ntags\n  Input should be a valid list of strings"))
				return
			}
			sent.Tags = tags
		}
	}
	res, err := s.Rules.CheckCard(ctx, system, entity, sent)
	if err != nil {
		reply(nil, err)
		return
	}
	reply(map[string]any{"ok": res.OK, "issues": res.Issues, "data": res.Result.Data}, nil)
}

// replaceOptions — list_replace_character_options: свободные персонажи стола и одобренные заявки игрока.
func (s *Server) replaceOptions(ctx context.Context, pipe *sessionPipe) ([]ordered, error) {
	sid, err := uuid.Parse(pipe.session)
	if err != nil {
		return nil, err
	}
	w, err := s.loadLive(ctx, sid)
	if err != nil {
		return nil, err
	}
	if w == nil {
		return nil, errors.New("session not found")
	}
	assigned := map[uuid.UUID]bool{}
	var current *uuid.UUID
	for _, p := range w.players {
		if p.characterID != nil {
			assigned[*p.characterID] = true
		}
		if p.user != nil && *p.user == pipe.user.ID && current == nil {
			current = p.characterID
		}
	}
	free := func(id uuid.UUID) bool { return !assigned[id] || current != nil && *current == id }
	out := []ordered{}
	ids := w.ids["player_character"]
	if len(ids) > 0 {
		rows, err := s.DB.Query(ctx, `SELECT id, name, short_desc FROM player_character WHERE id = ANY($1)`, ids)
		if err != nil {
			return nil, err
		}
		type row struct {
			name  string
			short *string
		}
		found := map[uuid.UUID]row{}
		for rows.Next() {
			var id uuid.UUID
			var r row
			if err := rows.Scan(&id, &r.name, &r.short); err != nil {
				rows.Close()
				return nil, err
			}
			found[id] = r
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
		for _, id := range ids {
			r, ok := found[id]
			if !ok || !free(id) {
				continue
			}
			out = append(out, ordered{}.set("id", id.String()).set("name", r.name).set("short_desc", r.short).
				set("source", "scenario").set("application_id", nil))
		}
	}
	// inner.rule_id_str — правила стола; у Python сравнение с NULL ничего не находит.
	system := w.rule
	rows, err := s.DB.Query(ctx, `SELECT id, player_character_id, name FROM character_application
		WHERE user_id = $1 AND status = 'approved' AND rule_id_str = $2 ORDER BY ctid`, pipe.user.ID, system)
	if err != nil {
		return nil, err
	}
	type app struct {
		id   uuid.UUID
		pc   *uuid.UUID
		name string
	}
	apps := []app{}
	for rows.Next() {
		var a app
		if err := rows.Scan(&a.id, &a.pc, &a.name); err != nil {
			rows.Close()
			return nil, err
		}
		apps = append(apps, a)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, a := range apps {
		if a.pc == nil || !free(*a.pc) {
			continue
		}
		dict, err := characterDict(ctx, s.DB, a.id)
		if err != nil {
			return nil, err
		}
		// row.get("name") or app.name.
		name := json.RawMessage(nil)
		if n := dict.get("name"); len(n) > 0 && string(n) != `""` && !isNull(n) {
			name = n
		} else {
			name, _ = json.Marshal(a.name)
		}
		short := dict.get("short_desc")
		if short == nil {
			short = json.RawMessage("null")
		}
		out = append(out, ordered{}.set("id", a.pc.String()).with("name", name).with("short_desc", short).
			set("source", "application").set("application_id", a.id.String()))
	}
	return out, nil
}
