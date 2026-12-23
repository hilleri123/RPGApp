package core

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Ручки Telegram-бота — /bot (app/routes/bot.py, app/services/bot_lobby_service.py): создать
// лобби с игроками и привязать к нему тему форума. Больше боту ничего нельзя.

func (s *Server) botRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /bot/lobbies", s.botLobby)
	mux.HandleFunc("PUT /bot/lobbies/{lobby_id}/topic", s.botTopic)
}

// requireService — сервис с этим правом (service("право") на Python).
func (s *Server) requireService(r *http.Request, scope string) error {
	kind, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	token = strings.TrimSpace(token)
	if !strings.EqualFold(kind, "bearer") || token == "" {
		return failure{status: http.StatusUnauthorized, detail: "Нужен токен сервиса"}
	}
	refused := failure{status: http.StatusForbidden, detail: "У этого токена нет нужного права"}
	scopes, err := s.Keys.Service(r.Context(), token)
	if err != nil {
		// Годный токен человека — не сервис, но и не «не авторизован».
		if _, err := s.userID(r.Context(), token); err == nil {
			return refused
		}
		return notSignedIn
	}
	if !slices.Contains(scopes, scope) {
		return refused
	}
	return nil
}

// newLobby — пустое закрытое лобби мастера (create_lobby на Python). Боту сразу пишется группа,
// где лобби создали.
func (s *Server) newLobby(ctx context.Context, name string, maxPlayers int, master User, chat, thread *int64) (ordered, error) {
	id := uuid.New()
	empty := json.RawMessage("[]")
	doc := ordered{}.
		set("name", name).
		set("created_at", pyTime(time.Now().UTC())).
		set("max_players", maxPlayers).
		with("players", empty).with("users", empty).
		set("scenario", nil).set("launched_scenario_id", nil).set("party_id", nil).
		with("session_tags", empty).set("campaign_id", nil).
		with("characters", empty).with("imported_characters", empty).with("banned_user_ids", empty).
		set("is_open", false).
		with("invited_users", empty).with("online_user_ids", empty).
		set("jitsi_room_url", "").set("jitsi_password", "").
		set("telegram_topic_id", nil).set("telegram_chat_id", nil).set("telegram_thread_id", nil).
		set("id", id).
		with("master", userDump(master))
	body, _ := json.Marshal(doc)
	if err := s.Redis.Do(ctx, "JSON.SET", lobbyKey(id.String()), ".", string(body)).Err(); err != nil {
		return nil, err
	}
	if err := s.touchLobby(ctx, id.String()); err != nil {
		return nil, err
	}
	if s.Bot != nil {
		s.Bot.Send(map[string]any{"event": "lobby_created", "lobby_id": id.String(), "lobby_name": name,
			"telegram_id": master.TelegramID})
	}
	if chat != nil && *chat != 0 {
		if thread != nil && *thread == 0 {
			thread = nil
		}
		if err := s.setLobbyField(ctx, id.String(), "telegram_chat_id", *chat); err != nil {
			return nil, err
		}
		if err := s.setLobbyField(ctx, id.String(), "telegram_thread_id", thread); err != nil {
			return nil, err
		}
		doc = doc.set("telegram_chat_id", *chat).set("telegram_thread_id", thread)
	}
	return doc, nil
}

func normalizeTg(v string) string {
	return strings.ToLower(strings.TrimFunc(strings.TrimLeft(v, "@"), unicode.IsSpace))
}

type botUser struct {
	ID         uuid.UUID `json:"id"`
	TelegramID *int64    `json:"telegram_id"`
	Tg         *string   `json:"tg"`
	FullName   *string   `json:"full_name"`
}

type botLobbyOut struct {
	Error         *string           `json:"error"`
	Lobby         map[string]string `json:"lobby"`
	Invited       []botUser         `json:"invited"`
	NotFound      []string          `json:"not_found"`
	SkippedMaster []string          `json:"skipped_master"`
	Notified      int               `json:"notified"`
}

func botRefusal(text string) botLobbyOut {
	return botLobbyOut{Error: &text, Invited: []botUser{}, NotFound: []string{}, SkippedMaster: []string{}}
}

// botMaster — мастер по Telegram, а если его ещё не привязали — по нику. Чужую, уже привязанную
// запись не отдаём: к Telegram её привяжет первый вход по ссылке.
func (s *Server) botMaster(ctx context.Context, telegram int64, username *string) (*User, error) {
	u, err := scanUser(s.DB.QueryRow(ctx, `SELECT `+userColumns+` FROM "user" WHERE telegram_id = $1 LIMIT 1`, telegram))
	if err == nil {
		return &u, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	if username == nil || *username == "" {
		return nil, nil
	}
	u, err = scanUser(s.DB.QueryRow(ctx, `SELECT `+userColumns+` FROM "user" WHERE lower(tg) = $1 LIMIT 1`,
		normalizeTg(*username)))
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && u.TelegramID != nil) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &u, nil
}

func (s *Server) botLobby(w http.ResponseWriter, r *http.Request) {
	if err := s.requireService(r, "lobbies"); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxBody))
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	b, err := modelBody(raw)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	b.Required("master_telegram_id")
	telegram := b.Int("master_telegram_id", 0)
	username := b.Str("master_username", true)
	name := ""
	if v := b.Str("lobby_name", false); v != nil {
		name = *v
		if utf8.RuneCountInString(name) > 300 {
			b.bad("lobby_name", "string_too_long", "String should have at most 300 characters")
		}
	}
	usernames := b.List("tg_usernames")
	if len(usernames) > 50 {
		b.bad("tg_usernames", "too_long", "List should have at most 50 items after validation")
	}
	chat, thread := b.IntOrNil("chat_id"), b.IntOrNil("thread_id")
	if err := b.Err(); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	master, err := s.botMaster(ctx, int64(telegram), username)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	if master == nil {
		write(w, http.StatusOK, botRefusal("Вы не зарегистрированы в приложении. Сначала войдите через /link в личке бота."))
		return
	}
	if !master.CanBeMaster {
		write(w, http.StatusOK, botRefusal("У вас нет роли мастера. Обратитесь к администратору."))
		return
	}
	var unique []string
	seen := map[string]bool{}
	for _, raw := range usernames {
		key := normalizeTg(raw)
		if key == "" || seen[key] {
			continue
		}
		seen[key] = true
		unique = append(unique, key)
	}
	found := map[string]User{}
	if len(unique) > 0 {
		rows, err := s.DB.Query(ctx, `SELECT `+userColumns+` FROM "user" WHERE lower(tg) = ANY($1) ORDER BY ctid`, unique)
		if err != nil {
			s.answer(w, r, nil, err)
			return
		}
		users, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (User, error) { return scanUser(row) })
		if err != nil {
			s.answer(w, r, nil, err)
			return
		}
		for _, u := range users {
			if u.Tg != nil && *u.Tg != "" {
				found[normalizeTg(*u.Tg)] = u
			}
		}
	}
	out := botLobbyOut{Invited: []botUser{}, NotFound: []string{}, SkippedMaster: []string{}}
	var invited []User
	for _, key := range unique {
		u, ok := found[key]
		switch {
		case !ok:
			out.NotFound = append(out.NotFound, key)
		case u.ID == master.ID:
			out.SkippedMaster = append(out.SkippedMaster, key)
		default:
			invited = append(invited, u)
		}
	}
	if strings.TrimFunc(name, unicode.IsSpace) == "" {
		who := "мастера"
		if master.FullName != nil && *master.FullName != "" {
			who = *master.FullName
		} else if master.Tg != nil && *master.Tg != "" {
			who = *master.Tg
		}
		name = "Лобби " + who
	} else {
		name = strings.TrimFunc(name, unicode.IsSpace)
	}
	var chatID, threadID *int64
	if chat != nil {
		v := int64(*chat)
		chatID = &v
	}
	if thread != nil {
		v := int64(*thread)
		threadID = &v
	}
	doc, err := s.newLobby(ctx, name, max(4, len(invited)+1), *master, chatID, threadID)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	id := doc.str("id")
	// Приглашённые — не «подключённые»: в users лежат только те, у кого открыт сокет.
	var ids []uuid.UUID
	for _, u := range invited {
		if _, err := s.invite(ctx, id, u); err != nil {
			s.answer(w, r, nil, err)
			return
		}
		ids = append(ids, u.ID)
		out.Invited = append(out.Invited, botUser{ID: u.ID, TelegramID: u.TelegramID, Tg: u.Tg, FullName: u.FullName})
	}
	if len(ids) > 0 {
		telegrams, err := s.telegramIDs(ctx, ids...)
		if err != nil {
			s.answer(w, r, nil, err)
			return
		}
		masterName := master.FullName
		if masterName == nil || *masterName == "" {
			masterName = master.Tg
		}
		for _, t := range telegrams {
			if s.Bot != nil {
				s.Bot.Send(map[string]any{"event": "lobby_invited", "telegram_id": t, "lobby_id": id,
					"lobby_name": name, "master_name": masterName, "next_path": "/lobby/" + id})
			}
		}
		out.Notified = len(telegrams)
	}
	out.Lobby = map[string]string{"id": id, "name": name}
	write(w, http.StatusOK, out)
}

func (s *Server) botTopic(w http.ResponseWriter, r *http.Request) {
	if err := s.requireService(r, "lobbies"); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxBody))
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	b, err := modelBody(raw)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	b.Required("topic_id")
	topic := b.Int("topic_id", 0)
	if err := b.Err(); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ctx := r.Context()
	id := r.PathValue("lobby_id")
	exists, err := s.lobbyExists(ctx, id)
	if err == nil && !exists {
		err = failure{status: http.StatusNotFound, detail: "Лобби не найдено"}
	}
	if err == nil {
		err = s.setLobbyField(ctx, id, "telegram_topic_id", topic)
	}
	s.answer(w, r, map[string]bool{"ok": true}, err)
}
