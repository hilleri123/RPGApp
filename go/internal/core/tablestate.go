package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/redis/go-redis/v9"
)

// Что с комнатами сервиса стола — POST /internal/tables/state (routes/table_session.py,
// services/table_room.py). Ядро сервису не звонит: он сам раз в секунду спрашивает про свои
// комнаты. Игра: открыта ли и что играет; заодно он сообщает, слышна ли музыка в комнате, и
// очередь переключается между браузерами и комнатой. Лобби: не стало ли игрой, а ссылка на
// комнату ложится в лобби.
//
// Когда сервис замолчал, музыка возвращается в браузеры: watchMusic.

const (
	tableHeard = "table:heard"
	tableMoved = "table:moved:"
)

func (s *Server) tableStateRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /internal/tables/state", s.tablesState)
}

type tableRoom struct {
	label    string
	music    bool
	roomURL  string
	password string
}

// tableRooms — StateIn: rooms — объект не больше 200 комнат, у комнаты только bool и строки.
// tableRooms — StateIn: rooms — словарь комнат RoomIn, не больше 200. Ошибка — 422 по всем полям
// разом, как у pydantic; ok=false — тело, которое Go не разберёт так же (ключ комнаты дважды).
func tableRooms(raw []byte) ([]tableRoom, bool, error) {
	b, err := modelBody(raw)
	if err != nil {
		return nil, true, err
	}
	bad := func(loc []any, kind, msg string) {
		b.problems = append(b.problems, problem{Type: kind, Loc: loc, Msg: msg})
	}
	roomsRaw := b.Raw("rooms")
	if roomsRaw == nil {
		bad([]any{"body", "rooms"}, "missing", "Field required")
		return nil, true, b.Err()
	}
	text := string(roomsRaw)
	labels := parseOrdered(&text)
	var check map[string]json.RawMessage
	if json.Unmarshal(roomsRaw, &check) != nil || check == nil {
		bad([]any{"body", "rooms"}, "dict_type", "Input should be a valid dictionary")
		return nil, true, b.Err()
	}
	if len(labels) != len(check) {
		return nil, false, nil // повтор ключа: dict у Python оставит последний
	}
	out := make([]tableRoom, 0, len(labels))
	for _, l := range labels {
		at := []any{"body", "rooms", l.key}
		var fields map[string]json.RawMessage
		if json.Unmarshal(l.val, &fields) != nil || fields == nil {
			bad(at, "model_attributes_type", "Input should be a valid dictionary or object to extract fields from")
			continue
		}
		room := tableRoom{label: l.key}
		if v, ok := fields["music"]; ok {
			flag, kind := laxBool(v)
			switch kind {
			case "":
				room.music = flag
			case "bool_parsing":
				bad(append(slices.Clone(at), "music"), kind, "Input should be a valid boolean, unable to interpret input")
			default:
				bad(append(slices.Clone(at), "music"), kind, "Input should be a valid boolean")
			}
		}
		for _, f := range []struct {
			name   string
			target *string
		}{{"room_url", &room.roomURL}, {"password", &room.password}} {
			if v, ok := fields[f.name]; ok && (isNull(v) || json.Unmarshal(v, f.target) != nil) {
				bad(append(slices.Clone(at), f.name), "string_type", "Input should be a valid string")
			}
		}
		out = append(out, room)
	}
	if len(check) > 200 && len(b.problems) == 0 { // длину pydantic проверяет после самих комнат
		bad([]any{"body", "rooms"}, "too_long",
			fmt.Sprintf("Dictionary should have at most 200 items after validation, not %d", len(check)))
	}
	return out, true, b.Err()
}

func (s *Server) tablesState(w http.ResponseWriter, r *http.Request) {
	if err := s.requireService(r, "table"); err != nil {
		s.answer(w, r, nil, err)
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxBody))
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	rooms, ok, err := tableRooms(raw)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	if !ok {
		r.Body, r.ContentLength = io.NopCloser(bytes.NewReader(raw)), int64(len(raw))
		s.toPython(w, r)
		return
	}
	out := ordered{}
	for _, room := range rooms {
		state, err := s.roomState(r.Context(), room)
		if err != nil {
			// Одна сломанная игра не оставляет без ответа остальные столы.
			s.Log.Warn("не узнать, что с комнатой", "room", room.label, "err", err)
			continue
		}
		out = out.set(room.label, state)
	}
	s.answer(w, r, out, nil)
}

// gameOpen — игра есть в базе и идёт.
func (s *Server) gameOpen(ctx context.Context, id uuid.UUID) (bool, error) {
	var active bool
	err := s.DB.QueryRow(ctx, `SELECT coalesce(is_active, false) FROM game_session WHERE id = $1`, id).Scan(&active)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return active, err
}

func (s *Server) roomState(ctx context.Context, room tableRoom) (any, error) {
	kind, raw, _ := strings.Cut(room.label, ":")
	id, err := pyUUIDString(raw)
	if err != nil {
		return nil, err
	}
	closed := ordered{}.set("state", "closed")
	if kind == "session" {
		open, err := s.gameOpen(ctx, id)
		if err != nil || !open {
			return closed, err
		}
		if err := s.noteMusic(ctx, id, room.music); err != nil {
			return nil, err
		}
		audio, err := s.audioSnapshot(ctx, id)
		if err != nil {
			return nil, err
		}
		return ordered{}.set("state", "open").set("audio", audio), nil
	}

	movedTo, err := s.Redis.Get(ctx, tableMoved+id.String()).Result()
	if err != nil && !errors.Is(err, redis.Nil) {
		return nil, err
	}
	if movedTo != "" {
		game, err := pyUUIDString(movedTo)
		if err != nil {
			return nil, err
		}
		// Игра кончилась, а лобби живёт: оно снова само по себе.
		open, err := s.gameOpen(ctx, game)
		if err != nil {
			return nil, err
		}
		if open {
			return ordered{}.set("state", "moved").set("moved_to", "session:"+movedTo), nil
		}
	}
	lobby := id.String()
	exists, err := s.lobbyExists(ctx, lobby)
	if err != nil || !exists {
		return closed, err
	}
	changed, err := s.showRoom(ctx, lobby, room.roomURL, room.password)
	if err != nil {
		return nil, err
	}
	if changed {
		if err := s.broadcastLobby(ctx, lobby); err != nil {
			return nil, err
		}
	}
	return ordered{}.set("state", "open"), nil
}

// pyUUIDString — UUID(строка) у Python: скобки, дефисы и регистр ему не важны.
func pyUUIDString(raw string) (uuid.UUID, error) {
	v := strings.ReplaceAll(strings.ReplaceAll(raw, "urn:", ""), "uuid:", "")
	v = strings.ReplaceAll(strings.Trim(v, "{}"), "-", "")
	if len(v) != 32 {
		return uuid.Nil, errors.New("badly formed hexadecimal UUID string")
	}
	return uuid.Parse(v)
}

// showRoom — LobbyManager.show_room: куда звать игроков. Отвечает, изменилось ли что-то.
func (s *Server) showRoom(ctx context.Context, lobby, roomURL, password string) (bool, error) {
	unlock := lockLobby(lobby)
	defer unlock()
	doc, err := s.lobbyDoc(ctx, lobby)
	if err != nil || doc == nil {
		return false, err
	}
	same := func(key, want string) bool {
		var got *string
		return json.Unmarshal(doc.get(key), &got) == nil && got != nil && *got == want
	}
	if same("jitsi_room_url", roomURL) && same("jitsi_password", password) {
		return false, nil
	}
	if err := s.setLobbyField(ctx, lobby, "jitsi_room_url", roomURL); err != nil {
		return false, err
	}
	return true, s.setLobbyField(ctx, lobby, "jitsi_password", password)
}

// noteMusic — _note_music: слышна ли музыка игры в комнате. Когда это меняется, очередь
// переключается; пока слышна, отметка времени свежая — по ней watchMusic вернёт музыку в браузеры.
func (s *Server) noteMusic(ctx context.Context, sid uuid.UUID, heard bool) error {
	known, err := s.Redis.HExists(ctx, tableHeard, sid.String()).Result()
	if err != nil {
		return err
	}
	if heard != known {
		if err := s.routeMusic(ctx, sid, heard); err != nil {
			return err
		}
	}
	if heard {
		now := float64(time.Now().UnixMicro()) / 1e6
		return s.Redis.HSet(ctx, tableHeard, sid.String(), strconv.FormatFloat(now, 'f', -1, 64)).Err()
	}
	if known {
		return s.Redis.HDel(ctx, tableHeard, sid.String()).Err()
	}
	return nil
}

// routeMusic — route_music: где слышна очередь, в браузерах (web) или в комнате (jitsi).
func (s *Server) routeMusic(ctx context.Context, sid uuid.UUID, toRoom bool) error {
	var launched *uuid.UUID
	if err := s.DB.QueryRow(ctx, `SELECT launched_scenario_id FROM game_session WHERE id = $1`, sid).
		Scan(&launched); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	key := sessionKey(sid, launched)
	if n, err := s.Redis.Exists(ctx, key).Result(); err != nil || n == 0 {
		return err
	}
	target := "web"
	if toRoom {
		target = "jitsi"
	}
	release, err := s.tableQueue(ctx, sid)
	if err != nil {
		return err
	}
	changed, err := func() (bool, error) {
		defer release()
		raw, err := s.Redis.Do(ctx, "JSON.GET", key, "$.audio_player").Text()
		if err != nil {
			return false, err
		}
		var found []json.RawMessage
		if json.Unmarshal([]byte(raw), &found) != nil || len(found) != 1 {
			return false, errors.New("у мира игры нет плеера")
		}
		player, ok := readPlayer(found[0])
		if !ok {
			return false, errors.New("плеер игры не той формы")
		}
		if player.Via == target {
			return false, nil
		}
		value, _ := json.Marshal(target)
		return true, s.Redis.Do(ctx, "JSON.SET", key, "$.audio_player.via", string(value)).Err()
	}()
	if err != nil || !changed {
		return err
	}
	s.sessionChanged(ctx, sid.String(), []string{"audio_player"})
	return nil
}

// trackPath — track_path: путь трека внутри общего каталога media, без адреса браузера.
func trackPath(url string) (string, bool) {
	const marker = "/media/"
	i := strings.Index(url, marker)
	if i < 0 {
		return "", false
	}
	rel := url[i+len(marker):]
	rel, _, _ = strings.Cut(rel, "?")
	rel, _, _ = strings.Cut(rel, "#")
	// pathlib: ровно два ведущих «/» остаются корнем «//», больше — один «/».
	var parts []string
	if strings.HasPrefix(rel, "/") {
		n := len(rel) - len(strings.TrimLeft(rel, "/"))
		if n == 2 {
			parts = append(parts, "//")
		} else {
			parts = append(parts, "/")
		}
	}
	for _, p := range strings.Split(rel, "/") {
		if p == "" || p == "." {
			continue
		}
		if p == ".." {
			return "", false
		}
		parts = append(parts, p)
	}
	if len(parts) == 0 {
		return "", false
	}
	return strings.Join(parts, "/"), true
}

// audioSnapshot — audio_snapshot: что играет у игры, для плеера в комнате.
func (s *Server) audioSnapshot(ctx context.Context, sid uuid.UUID) (any, error) {
	w, err := s.loadLive(ctx, sid)
	if err != nil || w == nil {
		return nil, err
	}
	player, ok := s.audioPlayerOf(ctx, w)
	if !ok {
		return nil, errors.New("плеер игры не той формы")
	}
	var entry map[string]any
	for _, body := range w.audio {
		if id := uidOf(body["id"]); id != nil && player.CurrentEntryID != nil && *id == *player.CurrentEntryID {
			entry = body
			break
		}
	}
	if entry == nil {
		return nil, nil
	}
	url, _ := entry["track_url"].(string)
	rel, ok := trackPath(url)
	if !ok {
		return nil, nil
	}
	num := func(key string, fallback float64) float64 {
		if f, ok := numOf(entry[key]); ok {
			return f
		}
		return fallback
	}
	var end any
	if f, ok := numOf(entry["end_sec"]); ok {
		end = pyFloat(f)
	}
	at := ""
	if player.PositionAt != nil {
		at = pyIsoformat(time.Time(*player.PositionAt).UTC()) + "+00:00" // время с поясом UTC
	}
	return ordered{}.set("path", rel).
		set("volume", pyFloat(float64(player.Volume)*num("volume", 1))).
		set("loop", truthy(entry["loop"])).
		set("start_sec", pyFloat(num("start_sec", 0))).
		set("end_sec", end).
		set("playing", player.Playing).
		set("position_sec", pyFloat(float64(player.PositionSec))).
		set("position_at", at), nil
}

const (
	musicCheck = 5 * time.Second
	// musicSilence — сколько сервис стола может молчать, пока музыка ещё считается в комнате.
	musicSilence = 15 * time.Second
)

// watchMusic — watch_music: раз в 5 секунд.
func (s *Server) watchMusic(ctx context.Context) {
	t := time.NewTicker(musicCheck)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if err := s.reclaimMusic(ctx, time.Now()); err != nil && ctx.Err() == nil {
			s.Log.Warn("не проверить, где слышна музыка", "err", err)
		}
	}
}

// reclaimMusic — reclaim_music: сервис стола замолчал — музыка снова в браузерах, игра идёт дальше.
func (s *Server) reclaimMusic(ctx context.Context, now time.Time) error {
	heard, err := s.Redis.HGetAll(ctx, tableHeard).Result()
	if err != nil {
		return err
	}
	for raw, seen := range heard {
		at, err := strconv.ParseFloat(seen, 64)
		if err != nil {
			// float() у Python упал бы на всём обходе; здесь пропускаем одну игру.
			s.Log.Warn("отметка музыки не число", "session", raw, "value", seen)
			continue
		}
		if float64(now.UnixMicro())/1e6-at <= musicSilence.Seconds() {
			continue
		}
		s.Log.Warn("сервис стола молчит, музыка сессии снова в браузерах", "session", raw)
		sid, err := uuid.Parse(raw)
		if err != nil {
			// Такой игры нет: Python тоже лишь снял бы отметку.
			if err := s.Redis.HDel(ctx, tableHeard, raw).Err(); err != nil {
				return err
			}
			continue
		}
		if err := s.noteMusic(ctx, sid, false); err != nil {
			return err
		}
	}
	return nil
}
