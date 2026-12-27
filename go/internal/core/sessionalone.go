package core

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/jackc/pgx/v5"
)

// Стол без Python (NoPython, CORE_PYTHON=off). Сокет стола и наблюдателя Go держит один:
// оболочку шлёт при входе, пакеты рассылает после своих действий, как это делал сокет Python
// (routes/websocket/session.py). Чего Go ещё не умеет, он отказывает и пишет «нет у Go».

// Поля пакетов: что получает мастер, игрок и наблюдатель (managers/session/__init__.py).
var (
	journalFields = map[string]bool{
		"characters": true, "npcs": true, "items": true, "locations": true, "obstacles": true,
		"notes": true, "story_beats": true, "scenes": true, "actions": true, "logs": true, "audio_queue": true,
	}
	masterAlwaysFields = map[string]bool{
		"locations": true, "notes": true, "counters": true, "items": true, "characters": true, "npcs": true,
		"scenes": true, "notifications": true, "logs": true, "actions": true, "observers": true, "players": true,
		"settings": true, "audio": true, "audio_queue": true, "audio_player": true, "dispatches": true,
		"message_replies": true, "timeline": true, "presented_entity": true, "data_revealed_entities": true,
		"map_overlays": true,
	}
	playerAlwaysFields = map[string]bool{
		"locations": true, "characters": true, "scenes": true, "notifications": true, "logs": true, "actions": true,
		"settings": true, "audio_queue": true, "audio_player": true, "npcs": true, "items": true, "dispatches": true,
		"notes": true, "message_replies": true, "presented_entity": true, "self_player": true, "players": true,
		"player_seen": true, "map_overlays": true,
	}
	observerAlwaysFields = map[string]bool{
		"locations": true, "scenes": true, "observers": true, "players": true, "characters": true,
		"settings": true, "audio_queue": true, "presented_entity": true,
	}
	// playerSeenFields — поля, с которыми build_player_update кладёт и player_seen.
	playerSeenFields = []string{"locations", "characters", "npcs", "items", "map_overlays", "scenes", "player_seen"}
)

func keep(fields []string, allowed map[string]bool) []string {
	out := []string{}
	for _, f := range fields {
		if allowed[f] && !slices.Contains(out, f) {
			out = append(out, f)
		}
	}
	return out
}

// playerPacketFields — какие поля окажутся в пакете игрока: build_player_update дописывает
// npcs и items к рисункам и player_seen ко всему, что от него зависит.
func playerPacketFields(fields []string) []string {
	out := slices.Clone(fields)
	if slices.Contains(out, "map_overlays") {
		for _, f := range []string{"npcs", "items"} {
			if !slices.Contains(out, f) {
				out = append(out, f)
			}
		}
	}
	if !slices.Contains(out, "player_seen") && slices.ContainsFunc(out, func(f string) bool {
		return slices.Contains(playerSeenFields, f)
	}) {
		out = append(out, "player_seen")
	}
	return out
}

// deliveries — по замку на стол: пакет, собранный раньше, уходит раньше (session_m.delivery).
var deliveries sync.Map

func deliveryLock(session string) *sync.Mutex {
	lock, _ := deliveries.LoadOrStore(session, &sync.Mutex{})
	return lock.(*sync.Mutex)
}

// pushSession — после действия Go: пакеты мастеру и игрокам по полям без журнала, наблюдателям — свои.
func (s *Server) pushSession(ctx context.Context, session string, fields []string) {
	rest := []string{}
	for _, f := range fields {
		if !journalFields[f] {
			rest = append(rest, f)
		}
	}
	s.pushPackets(ctx, session, rest)
	s.pushObservers(ctx, session, fields)
}

// dependentFields — DEPENDENT_UPDATE_FIELDS: куда вложены изменённые объекты.
var dependentFields = map[string][]string{
	"characters": {"scenes", "players", "self_player"},
	"npcs":       {"scenes"},
	"items":      {"scenes", "characters"},
	"locations":  {"scenes"},
}

// reloadSession — reload_entities мастера: broadcast_updates по его полям, и журнальным тоже.
func (s *Server) reloadSession(ctx context.Context, session string, fields []string) {
	out := []string{}
	for _, f := range fields {
		if !slices.Contains(out, f) {
			out = append(out, f)
		}
	}
	for _, f := range slices.Clone(out) {
		for _, dep := range dependentFields[f] {
			if !slices.Contains(out, dep) {
				out = append(out, dep)
			}
		}
	}
	s.pushPackets(ctx, session, out)
}

// pushPackets — session_update мастеру и игрокам по этим полям (push_entity_updates).
func (s *Server) pushPackets(ctx context.Context, session string, rest []string) {
	mu := deliveryLock(session)
	mu.Lock()
	defer mu.Unlock()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if master, player := keep(rest, masterAlwaysFields), keep(rest, playerAlwaysFields); len(master)+len(player) > 0 {
		s.sessions.mu.Lock()
		pipes := []*sessionPipe{}
		for p := range s.sessions.pipes[session] {
			pipes = append(pipes, p)
		}
		s.sessions.mu.Unlock()
		sid, _ := uuid.Parse(session)
		w, err := s.loadLive(ctx, sid)
		if err != nil || w == nil {
			return
		}
		for _, p := range pipes {
			role, want := "player", playerPacketFields(player)
			if w.master == p.user.ID {
				role, want = "master", master
			} else if !w.isPlayer(p.user.ID) || len(player) == 0 {
				continue
			}
			if len(want) == 0 {
				continue
			}
			raw, err := s.sessionUpdate(ctx, session, p.user.ID, role, want)
			if err != nil {
				s.Log.Warn("нет у Go: пакет стола", "session", session, "role", role, "fields", want, "reason", err.Error())
				continue
			}
			_ = p.client.write(raw)
		}
	}
}

// observerHub — сокеты наблюдателей по коду, как observer_channels у Python.
type observerHub struct {
	mu    sync.Mutex
	conns map[string]map[*lobbyConn]bool
}

func (h *observerHub) add(code string, c *lobbyConn) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.conns == nil {
		h.conns = map[string]map[*lobbyConn]bool{}
	}
	if h.conns[code] == nil {
		h.conns[code] = map[*lobbyConn]bool{}
	}
	h.conns[code][c] = true
}

func (h *observerHub) remove(code string, c *lobbyConn) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.conns[code], c)
	if len(h.conns[code]) == 0 {
		delete(h.conns, code)
	}
}

func (h *observerHub) send(code string, raw []byte) {
	h.mu.Lock()
	list := []*lobbyConn{}
	for c := range h.conns[code] {
		list = append(list, c)
	}
	h.mu.Unlock()
	for _, c := range list {
		_ = c.write(raw)
	}
}

func (s *Server) pushObservers(ctx context.Context, session string, fields []string) {
	seen := keep(fields, observerAlwaysFields)
	if len(seen) == 0 {
		return
	}
	sid, err := uuid.Parse(session)
	if err != nil {
		return
	}
	w, err := s.loadLive(ctx, sid)
	if err != nil || w == nil {
		return
	}
	list, err := s.loadObservers(ctx, w)
	if err != nil {
		return
	}
	for _, o := range list {
		raw, _, err := s.observerUpdate(ctx, o.Code, seen)
		if err != nil {
			s.Log.Warn("нет у Go: пакет наблюдателя", "session", session, "fields", seen, "reason", err.Error())
			continue
		}
		s.observers.send(o.Code, withoutContacts(raw))
	}
}

// sessionAlone — сокет стола без Python: вход, оболочка, действия Go, отказ остальному.
func (s *Server) sessionAlone(ctx context.Context, pipe *sessionPipe, ws *websocket.Conn, watch *changeWatch) {
	client := pipe.client
	sid, err := uuid.Parse(pipe.session)
	if err != nil {
		_ = client.write(sessionNote("session_not_found", pipe.session))
		client.close(1000)
		return
	}
	var active bool
	err = s.DB.QueryRow(ctx, `SELECT is_active FROM game_session WHERE id = $1`, sid).Scan(&active)
	if err == nil && !active {
		_ = client.write(sessionNote("session_finished", pipe.session))
		client.close(1000)
		return
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		client.close(websocket.CloseInternalServerErr)
		return
	}
	w, err := s.loadLive(ctx, sid)
	if err != nil {
		client.close(websocket.CloseInternalServerErr)
		return
	}
	if w == nil {
		_ = client.write(sessionNote("session_not_found", pipe.session))
		client.close(1000)
		return
	}
	role := "player"
	switch {
	case w.master == pipe.user.ID:
		role = "master"
	case !w.isPlayer(pipe.user.ID):
		_ = client.write(forbiddenMessage(pipe.session, "not_member"))
		client.close(1000)
		return
	}
	// Оболочка собирается и сокет встаёт в список под замком доставки: пакет, который разошлют в этот
	// миг, либо уже вошёл в оболочку, либо дождётся сокета. Иначе вошедший его терял.
	mu := deliveryLock(pipe.session)
	mu.Lock()
	var once sync.Once
	unlock := func() { once.Do(mu.Unlock) }
	defer unlock()
	init, err := s.sessionInit(ctx, pipe.session, pipe.user.ID, role)
	if err != nil {
		s.Log.Warn("нет у Go: оболочка стола", "session", pipe.session, "role", role, "reason", err.Error())
		client.close(websocket.CloseInternalServerErr)
		return
	}
	if watch == nil {
		// Зона или номер журнала не прочитались: стол без изменений хуже, чем ещё одно подключение.
		s.Log.Warn("журнал стола не подключён, сокет закрыт", "session", pipe.session, "user", pipe.user.ID)
		client.close(websocket.CloseInternalServerErr)
		return
	}
	if client.write(init) != nil {
		return
	}
	// Python шлёт оболочку человеку, а не сокету (connection_manager.send_json): её получают
	// и другие его вкладки за этим столом.
	s.sessions.mu.Lock()
	others := []*sessionPipe{}
	for p := range s.sessions.pipes[pipe.session] {
		if p != pipe && p.user.ID == pipe.user.ID {
			others = append(others, p)
		}
	}
	s.sessions.mu.Unlock()
	for _, p := range others {
		_ = p.client.write(init)
	}
	s.changes.markReady(watch)
	s.sessions.add(pipe)
	unlock()
	defer s.sessions.remove(pipe)

	stop := make(chan struct{})
	defer close(stop)
	go keepAlive(client, stop)
	_ = ws.SetReadDeadline(time.Now().Add(3 * lobbyPing))
	ws.SetPongHandler(func(string) error { return ws.SetReadDeadline(time.Now().Add(3 * lobbyPing)) })
	for {
		kind, raw, err := ws.ReadMessage()
		if err != nil {
			break
		}
		_ = ws.SetReadDeadline(time.Now().Add(3 * lobbyPing))
		if kind != websocket.TextMessage {
			continue
		}
		var head struct {
			MsgType     string          `json:"msg_type"`
			RequestID   json.RawMessage `json:"request_id"`
			ClientMsgID json.RawMessage `json:"client_msg_id"`
			Fields      []string        `json:"fields"`
		}
		_ = json.Unmarshal(raw, &head)
		// rpc.try_handle — до всего остального: с request_id сообщение не действие.
		if len(head.RequestID) > 0 {
			var id any
			if json.Unmarshal(head.RequestID, &id) == nil && anyTruthy(id) {
				s.sessionRPC(ctx, pipe, role == "master", raw)
				continue
			}
		}
		done, why := s.trySessionAction(ctx, pipe, raw)
		if done {
			continue
		}
		switch {
		case head.MsgType == "request_sync":
		case head.MsgType == "reload_entities" && role == "master":
			s.reloadSession(ctx, pipe.session, head.Fields)
		default:
			s.Log.Warn("нет у Go: действие", "session", pipe.session, "user", pipe.user.ID, "msg_type", head.MsgType,
				"role", role, "why", why, incidentRaw(raw))
			s.ack(pipe, clientMsgID(head.ClientMsgID), false, false, true)
		}
	}
	_ = ws.Close()
}

func sessionNote(kind, session string) []byte {
	raw, _ := json.Marshal(map[string]string{"msg_type": kind, "session_id": session})
	return raw
}

// observerAlone — сокет наблюдателя без Python: observer_init при входе и по request_sync.
func (s *Server) observerAlone(ctx context.Context, code string, client *lobbyConn, ws *websocket.Conn) {
	s.observers.add(code, client)
	defer s.observers.remove(code, client)
	send := func() {
		built, _, err := s.observerInit(ctx, code)
		if err != nil {
			s.Log.Info("наблюдатель без стола", "code", code, "reason", err.Error())
			return
		}
		_ = client.write(withoutContacts(built))
	}
	send()
	stop := make(chan struct{})
	defer close(stop)
	go keepAlive(client, stop)
	_ = ws.SetReadDeadline(time.Now().Add(3 * lobbyPing))
	ws.SetPongHandler(func(string) error { return ws.SetReadDeadline(time.Now().Add(3 * lobbyPing)) })
	for {
		kind, raw, err := ws.ReadMessage()
		if err != nil {
			break
		}
		_ = ws.SetReadDeadline(time.Now().Add(3 * lobbyPing))
		var head struct {
			MsgType string `json:"msg_type"`
		}
		if kind == websocket.TextMessage && json.Unmarshal(raw, &head) == nil && head.MsgType == "request_sync" {
			send()
		}
	}
	_ = ws.Close()
}
