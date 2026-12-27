package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

// Лобби живёт в Redis документом RedisJSON по ключу lobby:{id}, как у ядра на Python
// (app/managers/lobby_manager.py): бот, кампании и сервис стола читают и правят тот же документ.
// Поля пишутся по одному, чтобы не затереть то, что в это время записал другой.

const (
	lobbyPrefix = "lobby"
	// Лобби, куда два дня никто не заходил и ничего не менял, Redis удаляет сам.
	lobbyIdle = 48 * time.Hour
)

func lobbyKey(id string) string { return lobbyPrefix + ":" + id }

// lobbyLocks — правки одного лобби идут по одной: у Python их разводил единственный поток.
var lobbyLocks sync.Map

func lockLobby(id string) func() {
	m, _ := lobbyLocks.LoadOrStore(id, &sync.Mutex{})
	mu := m.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

func (s *Server) lobbyExists(ctx context.Context, id string) (bool, error) {
	n, err := s.Redis.Exists(ctx, lobbyKey(id)).Result()
	return n == 1, err
}

func (s *Server) touchLobby(ctx context.Context, id string) error {
	return s.Redis.Expire(ctx, lobbyKey(id), lobbyIdle).Err()
}

// lobbyDoc — весь документ лобби; nil — лобби нет.
func (s *Server) lobbyDoc(ctx context.Context, id string) (ordered, error) {
	raw, err := s.Redis.Do(ctx, "JSON.GET", lobbyKey(id)).Text()
	if errors.Is(err, redis.Nil) || raw == "" {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	doc := parseOrdered(&raw)
	if doc == nil {
		doc = ordered{}
	}
	return doc, nil
}

// lobbyField — поле лобби; nil — поля нет (лобби, созданные до его появления) или оно null.
func (s *Server) lobbyField(ctx context.Context, id, field string) (json.RawMessage, error) {
	raw, err := s.Redis.Do(ctx, "JSON.GET", lobbyKey(id), "."+field).Text()
	if errors.Is(err, redis.Nil) {
		return nil, nil
	}
	if err != nil {
		if strings.Contains(err.Error(), "does not exist") || strings.Contains(err.Error(), "not exist") {
			return nil, nil
		}
		return nil, err
	}
	if isNull(json.RawMessage(raw)) {
		return nil, nil
	}
	return json.RawMessage(raw), nil
}

func (s *Server) setLobbyField(ctx context.Context, id, field string, value any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return s.Redis.Do(ctx, "JSON.SET", lobbyKey(id), "."+field, string(raw)).Err()
}

func (s *Server) deleteLobby(ctx context.Context, id string) error {
	return s.Redis.Do(ctx, "JSON.DEL", lobbyKey(id)).Err()
}

// objects — список объектов JSON по одному, с прежним порядком ключей.
func objects(raw json.RawMessage) []ordered {
	var items []json.RawMessage
	if json.Unmarshal(raw, &items) != nil {
		return nil
	}
	out := make([]ordered, 0, len(items))
	for _, it := range items {
		text := string(it)
		o := parseOrdered(&text)
		if o == nil {
			o = ordered{}
		}
		out = append(out, o)
	}
	return out
}

func (o ordered) without(key string) ordered {
	out := ordered{}
	for _, p := range o {
		if p.key != key {
			out = append(out, p)
		}
	}
	return out
}

func (o ordered) set(key string, v any) ordered {
	raw, _ := json.Marshal(v)
	return o.with(key, raw)
}

// str — строковое значение поля: str(d.get(key)) для строк и uuid.
func (o ordered) str(key string) string {
	raw := o.get(key)
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	return ""
}

// object — вложенный объект поля.
func (o ordered) object(key string) ordered {
	raw := string(o.get(key))
	if raw == "" {
		return ordered{}
	}
	if out := parseOrdered(&raw); out != nil {
		return out
	}
	return ordered{}
}

func listJSON(items []ordered) []json.RawMessage {
	out := make([]json.RawMessage, 0, len(items))
	for _, it := range items {
		raw, _ := json.Marshal(it)
		out = append(out, raw)
	}
	return out
}

// sameID — str(a) == str(b) у Python для id из JSON.
func sameID(a string, b uuid.UUID) bool { return a == b.String() }

// ── Рассылка: Lobby(**data).model_dump(mode="json") ────────────────────────────

type lobbyPlayer struct {
	GameSessionID *uuid.UUID `json:"game_session_id"`
	CharacterID   *uuid.UUID `json:"character_id"`
	Name          string     `json:"name"`
	ID            uuid.UUID  `json:"id"`
	ApplicationID *uuid.UUID `json:"application_id"`
	JoinedAt      *pyStamp   `json:"joined_at"`
	User          userOut    `json:"user"`
	IsReady       *bool      `json:"is_ready"`
	IsActive      bool       `json:"is_active"`
	Color         *string    `json:"color"`
	IconURL       *string    `json:"icon_url"`
	ImgURL        *string    `json:"img_url"`
}

// pyStamp — время, как его пишет pydantic: с Z у UTC и без зоны у наивного.
type pyStamp struct {
	t     time.Time
	naive bool
}

func (p *pyStamp) UnmarshalJSON(raw []byte) error {
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return err
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		p.t = t
		return nil
	}
	t, err := time.Parse("2006-01-02T15:04:05.999999999", s)
	if err != nil {
		return err
	}
	p.t, p.naive = t, true
	return nil
}

func (p pyStamp) MarshalJSON() ([]byte, error) {
	if p.naive {
		out := p.t.Format("2006-01-02T15:04:05")
		if us := p.t.Nanosecond() / 1000; us != 0 {
			out += "." + leftPad(us)
		}
		return []byte(`"` + out + `"`), nil
	}
	t := p.t
	_, offset := t.Zone()
	if offset == 0 {
		return pyTime(t).MarshalJSON()
	}
	out := t.Format("2006-01-02T15:04:05")
	if us := t.Nanosecond() / 1000; us != 0 {
		out += "." + leftPad(us)
	}
	return []byte(`"` + out + t.Format("-07:00") + `"`), nil
}

func leftPad(us int) string {
	s := "000000" + itoa(us)
	return s[len(s)-6:]
}

func itoa(n int) string {
	raw, _ := json.Marshal(n)
	return string(raw)
}

func nowStamp() *pyStamp { return &pyStamp{t: time.Now().UTC()} }

func normUser(raw json.RawMessage) (userOut, error) {
	u := userOut{IsActive: true}
	if err := json.Unmarshal(raw, &u); err != nil {
		return u, err
	}
	u.IconURL, u.ImgURL = httpURL(u.IconURL), httpURL(u.ImgURL)
	return u, nil
}

func normPlayer(raw json.RawMessage) (lobbyPlayer, error) {
	no, white := false, "#ffffff"
	p := lobbyPlayer{IsReady: &no, IsActive: true, Color: &white}
	if err := json.Unmarshal(raw, &p); err != nil {
		return p, err
	}
	var check struct {
		User json.RawMessage `json:"user"`
	}
	_ = json.Unmarshal(raw, &check)
	u, err := normUser(check.User)
	if err != nil {
		return p, err
	}
	p.User = u
	p.IconURL, p.ImgURL = httpURL(p.IconURL), httpURL(p.ImgURL)
	return p, nil
}

// lobbyItem — GameItemOut: предмет персонажа в лобби.
type lobbyItem struct {
	Name                  string          `json:"name"`
	Tags                  json.RawMessage `json:"tags"`
	DescriptionForMaster  *string         `json:"description_for_master"`
	DescriptionForPlayers *string         `json:"description_for_players"`
	IconURL               *string         `json:"icon_url"`
	ImgURL                *string         `json:"img_url"`
	QuestHTMLMark         *string         `json:"quest_html_mark"`
	CardVersion           *string         `json:"card_version"`
	ID                    uuid.UUID       `json:"id"`
	SourceEntityID        *uuid.UUID      `json:"source_entity_id"`
	CopiedFrom            *uuid.UUID      `json:"copied_from"`
	Data                  json.RawMessage `json:"data"`
	OwnedItems            json.RawMessage `json:"owned_items"`
}

// lobbyCharacter — PlayerCharacter: персонаж сценария или заявки в лобби.
type lobbyCharacter struct {
	Name           string          `json:"name"`
	ShortDesc      *string         `json:"short_desc"`
	Story          *string         `json:"story"`
	IconURL        *string         `json:"icon_url"`
	ImgURL         *string         `json:"img_url"`
	Tags           json.RawMessage `json:"tags"`
	LocationID     *uuid.UUID      `json:"location_id"`
	BoundUserID    *uuid.UUID      `json:"bound_user_id"`
	CardVersion    *string         `json:"card_version"`
	ID             uuid.UUID       `json:"id"`
	ApplicationID  *uuid.UUID      `json:"application_id"`
	SourceEntityID *uuid.UUID      `json:"source_entity_id"`
	CopiedFrom     *uuid.UUID      `json:"copied_from"`
	Data           json.RawMessage `json:"data"`
	OwnedItems     []lobbyItem     `json:"owned_items"`
	Containers     json.RawMessage `json:"containers"`
}

func rawOr(raw json.RawMessage, fallback string) json.RawMessage {
	if len(bytes.TrimSpace(raw)) == 0 {
		return json.RawMessage(fallback)
	}
	return raw
}

func normItem(raw json.RawMessage) (lobbyItem, error) {
	it := lobbyItem{}
	if err := json.Unmarshal(raw, &it); err != nil {
		return it, err
	}
	it.Tags = rawOr(it.Tags, "null")
	it.Data = rawOr(it.Data, "{}")
	it.OwnedItems = rawOr(it.OwnedItems, "[]")
	it.IconURL, it.ImgURL = httpURL(it.IconURL), httpURL(it.ImgURL)
	return it, nil
}

func normCharacter(raw json.RawMessage) (lobbyCharacter, error) {
	c := lobbyCharacter{}
	var owned struct {
		OwnedItems []json.RawMessage `json:"owned_items"`
	}
	if err := json.Unmarshal(raw, &owned); err != nil {
		return c, err
	}
	var plain map[string]json.RawMessage
	if err := json.Unmarshal(raw, &plain); err != nil {
		return c, err
	}
	delete(plain, "owned_items")
	rest, _ := json.Marshal(plain)
	if err := json.Unmarshal(rest, &c); err != nil {
		return c, err
	}
	c.Tags = rawOr(c.Tags, "null")
	c.Data = rawOr(c.Data, "{}")
	c.Containers = rawOr(c.Containers, "[]")
	c.IconURL, c.ImgURL = httpURL(c.IconURL), httpURL(c.ImgURL)
	c.OwnedItems = []lobbyItem{}
	for _, it := range owned.OwnedItems {
		item, err := normItem(it)
		if err != nil {
			return c, err
		}
		c.OwnedItems = append(c.OwnedItems, item)
	}
	return c, nil
}

// normList — Optional[List[X]] = []: нет поля — пустой список, null — null.
func normList[T any](doc ordered, key string, norm func(json.RawMessage) (T, error)) (any, error) {
	raw := doc.get(key)
	if raw == nil {
		return []T{}, nil
	}
	if isNull(raw) {
		return nil, nil
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, err
	}
	out := make([]T, 0, len(items))
	for _, it := range items {
		v, err := norm(it)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

func normUUID(raw json.RawMessage) (*uuid.UUID, error) {
	if raw == nil || isNull(raw) {
		return nil, nil
	}
	var id uuid.UUID
	if err := json.Unmarshal(raw, &id); err != nil {
		return nil, err
	}
	return &id, nil
}

func uuidItem(raw json.RawMessage) (uuid.UUID, error) {
	var id uuid.UUID
	err := json.Unmarshal(raw, &id)
	return id, err
}

func orRaw(raw json.RawMessage, fallback string) json.RawMessage {
	if raw == nil {
		return json.RawMessage(fallback)
	}
	return raw
}

// lobbyPayload — лобби для рассылки: документ, прочитанный моделью Lobby, и кто сейчас на связи.
// Не читается моделью — уходит как есть, как у Python.
func lobbyPayload(doc ordered, online []uuid.UUID) json.RawMessage {
	out, err := normLobby(doc, online)
	if err != nil {
		raw, _ := json.Marshal(doc)
		return raw
	}
	return out
}

func normLobby(doc ordered, online []uuid.UUID) (json.RawMessage, error) {
	out := ordered{}
	put := func(key string, v any) {
		out = out.set(key, v)
	}
	var name string
	if err := json.Unmarshal(doc.get("name"), &name); err != nil {
		return nil, err
	}
	put("name", name)
	if raw := doc.get("created_at"); raw == nil {
		put("created_at", nowStamp())
	} else if isNull(raw) {
		put("created_at", nil)
	} else {
		var at pyStamp
		if err := json.Unmarshal(raw, &at); err != nil {
			return nil, err
		}
		put("created_at", at)
	}
	var maxPlayers int
	if err := json.Unmarshal(doc.get("max_players"), &maxPlayers); err != nil {
		return nil, err
	}
	put("max_players", maxPlayers)
	players, err := normList(doc, "players", normPlayer)
	if err != nil {
		return nil, err
	}
	put("players", players)
	users, err := normList(doc, "users", normUser)
	if err != nil {
		return nil, err
	}
	put("users", users)
	out = out.with("scenario", orRaw(doc.get("scenario"), "null"))
	for _, key := range []string{"launched_scenario_id", "party_id"} {
		id, err := normUUID(doc.get(key))
		if err != nil {
			return nil, err
		}
		put(key, id)
	}
	var tags []string
	if raw := doc.get("session_tags"); raw != nil {
		if err := json.Unmarshal(raw, &tags); err != nil || tags == nil {
			return nil, errors.New("session_tags")
		}
	}
	if tags == nil {
		tags = []string{}
	}
	put("session_tags", tags)
	campaign, err := normUUID(doc.get("campaign_id"))
	if err != nil {
		return nil, err
	}
	put("campaign_id", campaign)
	for _, key := range []string{"characters", "imported_characters"} {
		list, err := normList(doc, key, normCharacter)
		if err != nil {
			return nil, err
		}
		put(key, list)
	}
	banned, err := normList(doc, "banned_user_ids", uuidItem)
	if err != nil {
		return nil, err
	}
	put("banned_user_ids", banned)
	open := false
	if raw := doc.get("is_open"); raw != nil {
		if err := json.Unmarshal(raw, &open); err != nil {
			return nil, err
		}
	}
	put("is_open", open)
	invited, err := normList(doc, "invited_users", normUser)
	if err != nil {
		return nil, err
	}
	put("invited_users", invited)
	if online == nil {
		online = []uuid.UUID{}
	}
	put("online_user_ids", online)
	for _, key := range []string{"jitsi_room_url", "jitsi_password"} {
		v := ""
		if raw := doc.get(key); raw != nil {
			if err := json.Unmarshal(raw, &v); err != nil {
				return nil, err
			}
		}
		put(key, v)
	}
	for _, key := range []string{"telegram_topic_id", "telegram_chat_id", "telegram_thread_id"} {
		var v *int64
		if raw := doc.get(key); raw != nil {
			if err := json.Unmarshal(raw, &v); err != nil {
				return nil, err
			}
		}
		put(key, v)
	}
	id, err := normUUID(doc.get("id"))
	if err != nil || id == nil {
		return nil, errors.New("id")
	}
	put("id", id)
	master, err := normUser(doc.get("master"))
	if err != nil {
		return nil, err
	}
	put("master", master)
	return json.Marshal(out)
}

// lobbyMembers — мастер, ожидающие и игроки: кому идёт рассылка (get_recipients, с повторами как есть).
func lobbyMembers(doc ordered) []uuid.UUID {
	var out []uuid.UUID
	if id, err := uuid.Parse(doc.object("master").str("id")); err == nil {
		out = append(out, id)
	}
	for _, u := range objects(doc.get("users")) {
		if id, err := uuid.Parse(u.str("id")); err == nil {
			out = append(out, id)
		}
	}
	for _, p := range objects(doc.get("players")) {
		if id, err := uuid.Parse(p.object("user").str("id")); err == nil {
			out = append(out, id)
		}
	}
	return out
}

// lobbyPeople — мастер, приглашённые, ожидающие и игроки по порядку, без повторов (online_user_ids).
func lobbyPeople(doc ordered) []uuid.UUID {
	var out []uuid.UUID
	seen := map[uuid.UUID]bool{}
	add := func(raw string) {
		id, err := uuid.Parse(raw)
		if err != nil || seen[id] {
			return
		}
		seen[id] = true
		out = append(out, id)
	}
	add(doc.object("master").str("id"))
	for _, key := range []string{"invited_users", "users"} {
		for _, u := range objects(doc.get(key)) {
			add(u.str("id"))
		}
	}
	for _, p := range objects(doc.get("players")) {
		add(p.object("user").str("id"))
	}
	return out
}

func lobbyRole(doc ordered, user uuid.UUID) (master, waiting, player bool) {
	master = sameID(doc.object("master").str("id"), user)
	for _, u := range objects(doc.get("users")) {
		if sameID(u.str("id"), user) {
			waiting = true
		}
	}
	for _, p := range objects(doc.get("players")) {
		if sameID(p.object("user").str("id"), user) {
			player = true
		}
	}
	return
}

func inList(doc ordered, key string, user uuid.UUID) bool {
	for _, u := range objects(doc.get(key)) {
		if sameID(u.str("id"), user) {
			return true
		}
	}
	return false
}

func isBanned(doc ordered, user uuid.UUID) bool {
	var banned []string
	_ = json.Unmarshal(doc.get("banned_user_ids"), &banned)
	for _, b := range banned {
		if b == user.String() {
			return true
		}
	}
	return false
}

func docBool(doc ordered, key string) bool {
	var v bool
	_ = json.Unmarshal(doc.get(key), &v)
	return v
}

// contactsOnlyOf — состояние лобби глазами человека: почта и Telegram остаются только его самого.
func contactsOnlyOf(raw json.RawMessage, me uuid.UUID) json.RawMessage {
	switch jsonKind(raw) {
	case '{':
		pairs := parseOrderedRaw(raw)
		person, mine := false, false
		for _, p := range pairs {
			var id string
			person = person || p.key == "full_name"
			if p.key == "id" && json.Unmarshal(p.val, &id) == nil {
				mine = sameID(id, me)
			}
		}
		out := make(ordered, 0, len(pairs))
		for _, p := range pairs {
			if person && !mine && (p.key == "email" || p.key == "telegram_id") {
				out = append(out, kv{p.key, json.RawMessage("null")})
			} else {
				out = append(out, kv{p.key, contactsOnlyOf(p.val, me)})
			}
		}
		b, _ := json.Marshal(out)
		return b
	case '[':
		var items []json.RawMessage
		if json.Unmarshal(raw, &items) != nil {
			return raw
		}
		for i := range items {
			items[i] = contactsOnlyOf(items[i], me)
		}
		b, _ := json.Marshal(items)
		return b
	}
	return raw
}
