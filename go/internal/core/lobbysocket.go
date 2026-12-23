package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
)

// Сокет лобби — /lobby/ws/{id}. Сокеты держим по комнате, а не по человеку целиком: у одного
// человека могут быть открыты два лобби, и рассылка одного не должна долетать во вкладку другого.

const (
	lobbyPing      = 20 * time.Second
	lobbyWriteWait = 10 * time.Second
	// LobbyChanged — канал Redis: ядро на Python поменяло лобби (сервис стола прислал комнату,
	// игрок сменил фото) и просит разослать его.
	LobbyChanged = "core:lobby_changed"
)

var lobbyUpgrader = websocket.Upgrader{
	ReadBufferSize: 4096, WriteBufferSize: 4096,
	// Ядро на Python источник не проверяло: сокет пускает по кукам входа.
	CheckOrigin: func(*http.Request) bool { return true },
}

type lobbyConn struct {
	ws *websocket.Conn
	mu sync.Mutex
}

func (c *lobbyConn) write(raw []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	_ = c.ws.SetWriteDeadline(time.Now().Add(lobbyWriteWait))
	return c.ws.WriteMessage(websocket.TextMessage, raw)
}

func (c *lobbyConn) close(code int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	_ = c.ws.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(code, ""),
		time.Now().Add(time.Second))
	_ = c.ws.Close()
}

type lobbyRoom struct {
	mu    sync.Mutex
	conns map[uuid.UUID][]*lobbyConn
	refs  int
	// sending — лобби читается и уходит по одному: иначе прочитанное раньше могло бы прийти
	// последним, и у человека осталось бы старое лобби.
	sending sync.Mutex
}

type lobbyHub struct {
	mu    sync.Mutex
	rooms map[string]*lobbyRoom
}

// roomKey — id лобби как его понимает Python: uuid в каноническом виде, иначе строка в нижнем регистре.
func roomKey(id string) string {
	text := strings.TrimSpace(id)
	if u, err := uuid.Parse(text); err == nil {
		return u.String()
	}
	return strings.ToLower(text)
}

// acquire — комната живёт, пока её держит хоть один сокет.
func (h *lobbyHub) acquire(id string) *lobbyRoom {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.rooms == nil {
		h.rooms = map[string]*lobbyRoom{}
	}
	key := roomKey(id)
	room := h.rooms[key]
	if room == nil {
		room = &lobbyRoom{conns: map[uuid.UUID][]*lobbyConn{}}
		h.rooms[key] = room
	}
	room.refs++
	return room
}

func (h *lobbyHub) release(id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	key := roomKey(id)
	if room := h.rooms[key]; room != nil {
		if room.refs--; room.refs <= 0 {
			delete(h.rooms, key)
		}
	}
}

// room — комната для рассылки. Если сокетов нет, рассылать некому: комната пустая и ничья.
func (h *lobbyHub) room(id string) *lobbyRoom {
	h.mu.Lock()
	defer h.mu.Unlock()
	if room := h.rooms[roomKey(id)]; room != nil {
		return room
	}
	return &lobbyRoom{conns: map[uuid.UUID][]*lobbyConn{}}
}

func (r *lobbyRoom) add(user uuid.UUID, c *lobbyConn) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.conns[user] = append(r.conns[user], c)
}

func (r *lobbyRoom) remove(user uuid.UUID, c *lobbyConn) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	list := r.conns[user]
	for i, x := range list {
		if x == c {
			list = append(list[:i:i], list[i+1:]...)
			if len(list) == 0 {
				delete(r.conns, user)
			} else {
				r.conns[user] = list
			}
			return true
		}
	}
	return false
}

func (r *lobbyRoom) online(user uuid.UUID) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.conns[user]) > 0
}

// send — во все сокеты человека в этой комнате. Сокет, куда не пишется, закрывается.
func (r *lobbyRoom) send(user uuid.UUID, raw json.RawMessage) {
	r.mu.Lock()
	list := append([]*lobbyConn(nil), r.conns[user]...)
	r.mu.Unlock()
	for _, c := range list {
		if err := c.write(raw); err != nil {
			if r.remove(user, c) {
				c.close(websocket.CloseNormalClosure)
			}
		}
	}
}

// broadcastLobby — лобби всем, кто в нём, с теми, кто сейчас на связи.
func (s *Server) broadcastLobby(ctx context.Context, id string) error {
	room := s.lobbies.room(id)
	room.sending.Lock()
	defer room.sending.Unlock()
	doc, err := s.lobbyDoc(ctx, id)
	if err != nil || doc == nil {
		return err
	}
	payload := s.lobbyPayload(room, doc)
	for _, member := range lobbyMembers(doc) {
		room.send(member, payload)
	}
	return nil
}

func (s *Server) lobbyPayload(room *lobbyRoom, doc ordered) json.RawMessage {
	online := []uuid.UUID{}
	for _, id := range lobbyPeople(doc) {
		if room.online(id) {
			online = append(online, id)
		}
	}
	return lobbyPayload(doc, online)
}

// Run — фоновые дела ядра до конца ctx: правки лобби, сделанные ядром на Python.
func (s *Server) Run(ctx context.Context) {
	sub := s.Redis.Subscribe(ctx, LobbyChanged)
	defer sub.Close()
	for msg := range sub.Channel() {
		if err := s.broadcastLobby(ctx, msg.Payload); err != nil && ctx.Err() == nil {
			s.Log.Warn("лобби не разослано", "lobby", msg.Payload, "err", err)
		}
	}
}

// ── сокет ─────────────────────────────────────────────────────────────────────

func (s *Server) lobbySocket(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("lobby_id")
	u, authErr := s.Who(w, r)
	// Продлённый вход уходит с ответом на рукопожатие.
	header := http.Header{}
	for _, c := range w.Header().Values("Set-Cookie") {
		header.Add("Set-Cookie", c)
	}
	ws, err := lobbyUpgrader.Upgrade(w, r, header)
	if err != nil {
		return
	}
	conn := &lobbyConn{ws: ws}
	if authErr != nil {
		conn.close(websocket.ClosePolicyViolation)
		return
	}
	room := s.lobbies.acquire(id)
	defer s.lobbies.release(id)
	room.add(u.ID, conn)
	ctx := context.WithoutCancel(r.Context())

	_ = ws.SetReadDeadline(time.Now().Add(3 * lobbyPing))
	ws.SetPongHandler(func(string) error { return ws.SetReadDeadline(time.Now().Add(3 * lobbyPing)) })
	stop := make(chan struct{})
	defer close(stop)
	go keepAlive(conn, stop)

	code := websocket.CloseNormalClosure
	defer func() {
		room.remove(u.ID, conn)
		conn.close(code)
		s.leaveLobby(ctx, id, room, u.ID)
	}()

	if err := s.enterLobby(ctx, id, room, u); err != nil {
		if !errors.Is(err, errLobbyGone) {
			s.Log.Error("сокет лобби упал", "lobby", id, "err", err)
			code = websocket.CloseInternalServerErr
		}
		return
	}
	for {
		_, raw, err := ws.ReadMessage()
		if err != nil {
			return
		}
		_ = ws.SetReadDeadline(time.Now().Add(3 * lobbyPing))
		done, err := s.lobbyMessage(ctx, id, room, u, raw)
		if err != nil {
			s.Log.Error("сокет лобби упал", "lobby", id, "err", err)
			code = websocket.CloseInternalServerErr
			return
		}
		if done {
			return
		}
	}
}

// keepAlive — пинг раз в 20 секунд, как у uvicorn: прокси не рвёт тихое соединение,
// а пропавший клиент отваливается сам.
func keepAlive(c *lobbyConn, stop <-chan struct{}) {
	t := time.NewTicker(lobbyPing)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			c.mu.Lock()
			err := c.ws.WriteControl(websocket.PingMessage, nil, time.Now().Add(lobbyWriteWait))
			c.mu.Unlock()
			if err != nil {
				return
			}
		}
	}
}

var errLobbyGone = errors.New("лобби нет или вход закрыт")

var lobbyClosedJSON = json.RawMessage(`{"msg_type":"lobby_closed"}`)

// enterLobby — кто вошёл: участник остаётся, новый ждёт, выгнанного и чужого в закрытое лобби не пускаем.
func (s *Server) enterLobby(ctx context.Context, id string, room *lobbyRoom, u User) error {
	unlock := lockLobby(id)
	doc, err := s.lobbyDoc(ctx, id)
	if err != nil {
		unlock()
		return err
	}
	if doc == nil {
		unlock()
		room.send(u.ID, lobbyClosedJSON)
		return errLobbyGone
	}
	master, waiting, player := lobbyRole(doc, u.ID)
	if !master && !waiting && !player {
		refusal := ""
		switch {
		case isBanned(doc, u.ID):
			refusal = string(lobbyErrorJSON("kicked", "Мастер закрыл для вас доступ к этому лобби"))
		case !docBool(doc, "is_open") && !inList(doc, "invited_users", u.ID):
			refusal = string(lobbyErrorJSON("closed", "Лобби закрыто: мастер должен добавить вас или открыть его для всех"))
		}
		if refusal != "" {
			unlock()
			room.send(u.ID, json.RawMessage(refusal))
			return errLobbyGone
		}
		if err := s.addUser(ctx, id, u); err != nil {
			unlock()
			return err
		}
	}
	// Человек вошёл: лобби живёт ещё два дня.
	err = s.touchLobby(ctx, id)
	unlock()
	if err != nil {
		return err
	}
	// Присутствие меняется при каждом входе, в том числе реконнекте игрока.
	return s.broadcastLobby(ctx, id)
}

// leaveLobby — закрытая вкладка не выкидывает человека, у которого открыта вторая:
// список ожидающих чистится по последнему сокету.
func (s *Server) leaveLobby(ctx context.Context, id string, room *lobbyRoom, user uuid.UUID) {
	unlock := lockLobby(id)
	exists, err := s.lobbyExists(ctx, id)
	if err == nil && exists && !room.online(user) {
		_, err = s.removeUser(ctx, id, user)
	}
	unlock()
	if err == nil && exists {
		err = s.broadcastLobby(ctx, id)
	}
	if err != nil {
		s.Log.Warn("выход из лобби не разослан", "lobby", id, "err", err)
	}
}

// lobbyMessage — одно сообщение сокета. done — сокет закрывается.
func (s *Server) lobbyMessage(ctx context.Context, id string, room *lobbyRoom, u User, raw []byte) (bool, error) {
	var msg map[string]json.RawMessage
	if err := json.Unmarshal(raw, &msg); err != nil || msg == nil {
		return false, fmt.Errorf("не JSON-объект: %w", err)
	}
	unlock := lockLobby(id)
	locked := true
	defer func() {
		if locked {
			unlock()
		}
	}()
	doc, err := s.lobbyDoc(ctx, id)
	if err != nil {
		return false, err
	}
	// Лобби могло истечь, пока вкладка стояла открытой.
	if doc == nil {
		room.send(u.ID, lobbyClosedJSON)
		return true, nil
	}
	if err := s.touchLobby(ctx, id); err != nil {
		return false, err
	}
	var kind string
	_ = json.Unmarshal(msg["msg_type"], &kind)
	if kind == "request_sync" {
		room.send(u.ID, s.lobbyPayload(room, doc))
		return false, nil
	}
	action, err := parseLobbyAction(msg)
	if err != nil {
		return false, err
	}
	master, waiting, player := lobbyRole(doc, u.ID)
	ok := false
	switch {
	case master && action.role == "master":
		if action.kind == "close_lobby" {
			return true, s.notifyClosed(ctx, id, doc)
		}
		if action.kind == "start_session" {
			message, refusal, err := s.startLobby(ctx, id, u)
			if err != nil {
				return false, err
			}
			if message != nil {
				members := lobbyMembers(doc)
				if fresh, err := s.lobbyDoc(ctx, id); err == nil && fresh != nil {
					members = lobbyMembers(fresh)
				}
				for _, member := range members {
					room.send(member, message)
				}
			} else if refusal != nil {
				room.send(u.ID, refusal)
			}
			return false, nil
		}
		ok, err = s.masterAction(ctx, id, u, action)
	case master:
	case waiting && action.role == "user":
		switch action.kind {
		case "user_become_player":
			ok, err = s.becomePlayer(ctx, id, u, action.player)
		case "user_leave":
			ok, err = s.removeUser(ctx, id, u.ID)
		}
	case waiting:
	case player && action.role == "player":
		ok, err = s.playerAction(ctx, id, u, action)
	}
	var refusal lobbyRefusal
	if errors.As(err, &refusal) {
		room.send(u.ID, lobbyErrorJSON(refusal.code, refusal.message))
		return false, nil
	}
	if err != nil {
		return false, err
	}
	unlock()
	locked = false
	if ok {
		return false, s.broadcastLobby(ctx, id)
	}
	return false, nil
}

func (s *Server) masterAction(ctx context.Context, id string, u User, a lobbyAction) (bool, error) {
	switch a.kind {
	case "select_scenario":
		return s.selectScenario(ctx, id, u, a.id)
	case "select_launched_scenario":
		return s.selectLaunched(ctx, id, u, a.id)
	case "select_party":
		return s.selectParty(ctx, id, a.id)
	case "select_campaign":
		return s.selectCampaign(ctx, id, u, a.id)
	case "select_tags":
		return s.selectTags(ctx, id, a.tags)
	case "set_lobby_open":
		return s.setLobbyOpen(ctx, id, a.flag)
	case "invite_user":
		return s.inviteUser(ctx, id, u, a.id)
	case "uninvite_user":
		return s.uninviteUser(ctx, id, a.id)
	case "kick_player":
		return s.kickPlayer(ctx, id, a.id)
	case "master_deselect_character":
		ok, err := s.clearCharacter(ctx, id, &a.id, nil)
		if !ok && err == nil && a.user != nil {
			ok, err = s.clearCharacter(ctx, id, nil, a.user)
		}
		if !ok && err == nil {
			return false, lobbyRefusal{"deselect_character_failed", "Не удалось сбросить персонажа у игрока"}
		}
		return ok, err
	}
	return false, nil
}

func (s *Server) playerAction(ctx context.Context, id string, u User, a lobbyAction) (bool, error) {
	switch a.kind {
	case "select_character":
		return s.selectHero(ctx, id, u, a.id)
	case "select_application_character":
		return s.selectApplicationHero(ctx, id, u, a.id)
	case "deselect_character":
		return s.clearCharacter(ctx, id, nil, &u.ID)
	case "player_ready":
		return s.setOwn(ctx, id, u.ID, "is_ready", a.flag)
	case "select_color":
		return s.setOwn(ctx, id, u.ID, "color", a.text)
	}
	return false, nil
}

// ── разбор действий (ActionBase.parse_action) ─────────────────────────────────

type lobbyAction struct {
	role, kind string
	id         uuid.UUID
	user       *uuid.UUID
	tags       []string
	flag       bool
	text       string
	player     playerCreate
}

// lobbyActionFields — обязательные поля действия: uuid, список строк, да/нет, строка, игрок.
var lobbyActionFields = map[string]map[string]string{
	"master": {
		"select_scenario": "scenario_id", "select_launched_scenario": "launched_scenario_id",
		"select_party": "party_id", "select_campaign": "campaign_id", "select_tags": "tags:list",
		"kick_player": "player_id", "master_deselect_character": "player_id", "set_lobby_open": "is_open:bool",
		"invite_user": "invite_user_id", "uninvite_user": "invite_user_id", "start_session": "", "close_lobby": "",
	},
	"user": {"user_become_player": "player:player", "user_leave": ""},
	"player": {"select_character": "character_id", "select_application_character": "application_id",
		"deselect_character": "", "player_ready": "is_ready:bool", "select_color": "color:str"},
}

func parseLobbyAction(msg map[string]json.RawMessage) (lobbyAction, error) {
	b := &Body{fields: msg}
	var a lobbyAction
	_ = json.Unmarshal(msg["user_role"], &a.role)
	_ = json.Unmarshal(msg["msg_type"], &a.kind)
	field, ok := lobbyActionFields[a.role][a.kind]
	if !ok {
		return a, errors.New("No matching action class found")
	}
	a.user = b.UUID("user_id")
	b.Time("created_at")
	name, kind, _ := strings.Cut(field, ":")
	if name != "" {
		b.Required(name)
		if b.Has(name) && b.Raw(name) == nil {
			b.bad(name, "null", "Input should not be null")
		}
	}
	switch {
	case name == "":
	case kind == "":
		if id := b.UUID(name); id != nil {
			a.id = *id
		}
	case kind == "list":
		a.tags = b.Strs(name)
	case kind == "bool":
		if v := b.LaxBool(name); v != nil {
			a.flag = *v
		}
	case kind == "str":
		if v := b.Str(name, false); v != nil {
			a.text = *v
		}
	case kind == "player":
		var fields map[string]json.RawMessage
		if json.Unmarshal(msg[name], &fields) != nil || fields == nil {
			b.bad(name, "model_type", "Input should be a valid dictionary")
			break
		}
		sub := &Body{fields: fields, root: b, loc: []any{"body", name}}
		sub.Required("name")
		if v := sub.Str("name", false); v != nil {
			a.player.name = *v
		}
		a.player.session, a.player.character = sub.UUID("game_session_id"), sub.UUID("character_id")
	}
	if err := b.Err(); err != nil {
		return a, fmt.Errorf("Validation error for %s/%s: %w", a.role, a.kind, err)
	}
	return a, nil
}

// ── ядро на Python ────────────────────────────────────────────────────────────

func pathEscape(s string) string { return url.PathEscape(s) }

// callPython — POST к ядру на Python от имени человека. Вход — короткий токен, подписанный
// прежним ключом ядра: куки сокета к этому времени могли устареть.
func (s *Server) callPython(ctx context.Context, u User, path string, out any) error {
	if s.SecretKey == "" {
		return errors.New("нет SECRET_KEY: не могу войти в ядро на Python")
	}
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"user_id": u.ID.String(), "token_type": "access", "exp": time.Now().Add(time.Minute).Unix(),
	}).SignedString([]byte(s.SecretKey))
	if err != nil {
		return err
	}
	target := s.Python.JoinPath(path)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target.String(), nil)
	if err != nil {
		return err
	}
	req.AddCookie(&http.Cookie{Name: "access_token", Value: token})
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("ядро на Python ответило %d на %s", resp.StatusCode, path)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}
