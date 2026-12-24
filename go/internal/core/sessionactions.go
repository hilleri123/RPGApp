package core

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Действия стола, которые Go выполняет сам (routes/websocket/session.py: perform). Остальные
// сокет отдаёт ядру на Python. Порядок как у него: разобрать, занять client_msg_id, встать в
// очередь стола, выполнить, подтвердить.

// SessionChanged — канал, по которому ядро на Python узнаёт о действии, выполненном здесь:
// пересобирает зоны своих сокетов и рассылает то, что не ходит журналом. Уйдёт вместе с Python.
const SessionChanged = "core:session_changed"

const (
	idemPrefix = "ws_idem:"
	idemTTL    = 15 * time.Minute
	idemMaxLen = 128
)

// sessionPipe — один сокет сессии: человек и стол.
type sessionPipe struct {
	session  string // как в пути: из него ключи client_msg_id у Python
	user     User
	client   *lobbyConn
	upstream *lobbyConn   // сокет к Python за этим клиентом
	trail    *shadowTrail // последние пакеты Python: по ним сверка отличает гонку от ошибки
}

// wsAction — разобранное сообщение. run выполняется в очереди стола над свежим миром;
// false без ошибки — отказ по правилам. fields — что поменялось, как у perform.
type wsAction struct {
	role, kind string
	fields     []string
	extra      *[]string // поля, которые действие добавило по ходу (рисунки холста)
	// after — что сделать после удачного действия и ответа (закрыть сокеты выгнанного).
	after func(s *Server)
	// scenes — действие правит строки session_scene. Мир, у которого сцены ещё в документе
	// Redis, ведёт Python: при чтении он сам перенесёт их в базу.
	scenes bool
	// logs — действие дописывает журнал стола; пока он только в документе Redis, ведёт Python.
	logs bool
	// runtime — действие у Python переписывает весь документ (set_runtime) и переносит его списки в базу.
	runtime bool
	// ready — Go берётся за действие, только если мир в нужном виде; иначе его ведёт Python.
	ready func(ctx context.Context, s *Server, w *liveWorld) bool
	run   func(ctx context.Context, s *Server, w *liveWorld, u User) (bool, error)
}

// wsParsers — разбор сообщений, которые Go выполняет сам.
var wsParsers = []func(*Body) (wsAction, bool){parseWallet, parseSceneAction, parseCanvasAction, parseMapAction,
	parseEntityAction, parseObstacleAction, parseContainerAction, parseItemAction, parseTimelineAction, parseNotificationAction, parseSettingsAction, parsePlayerAction, parseObserverAction, parseAudioAction, parseNoteAction, parsePresentAction, parseFactoryAction, parseExpositionAction, parseCueAction, parseTurnAction, parseReplaceAction, parseNoopAction}

func parseAction(b *Body) (wsAction, bool) {
	for _, parse := range wsParsers {
		if act, ok := parse(b); ok {
			return act, true
		}
	}
	return wsAction{}, false
}

// sessionAction выполняет сообщение, если Go его умеет. false — сообщение уходит Python как есть.
func (s *Server) sessionAction(ctx context.Context, p *sessionPipe, raw []byte) bool {
	done, _ := s.trySessionAction(ctx, p, raw)
	return done
}

// trySessionAction — то же и почему Go сообщение не взял: без Python это и есть «нет у Go».
func (s *Server) trySessionAction(ctx context.Context, p *sessionPipe, raw []byte) (bool, string) {
	sid, err := uuid.Parse(p.session)
	if err != nil || p.session != sid.String() {
		return false, "id стола"
	}
	b, err := parseBody(raw)
	if err != nil {
		return false, "не JSON"
	}
	act, ok := parseAction(b)
	if !ok {
		return false, "не разобрано"
	}
	w, err := s.loadLive(ctx, sid)
	if err != nil || w == nil {
		return false, "нет стола"
	}
	master := w.master == p.user.ID
	switch {
	case !master && !w.isPlayer(p.user.ID):
		return false, "не за столом"
	case act.scenes && !w.scenesStored:
		return false, "сцены в документе"
	case act.logs && !w.logsStored:
		return false, "журнал в документе"
	case act.runtime && w.docLists:
		return false, "списки в документе"
	case act.ready != nil && !act.ready(ctx, s, w):
		return false, "мир не готов"
	}
	msgID := clientMsgID(b.Raw("client_msg_id"))

	if msgID != "" {
		first, err := s.Redis.SetNX(ctx, idemKey(p.session, p.user.ID, msgID), "1", idemTTL).Result()
		// Сбой Redis игру не держит: выполняем, как Python.
		if err == nil && !first {
			s.ack(p, msgID, true, true, false)
			return true, ""
		}
	}

	ok, failed := false, false
	if (act.role == "master") == master {
		ok, err = s.perform(ctx, sid, p.user, act)
		if errors.Is(err, errHandOff) {
			// Go ничего не записал: сообщение уходит Python как есть, и повтор с этим id он примет.
			s.Log.Info("действие отдано Python", "session", p.session, "msg_type", act.kind)
			if msgID != "" {
				_ = s.Redis.Del(context.WithoutCancel(ctx), idemKey(p.session, p.user.ID, msgID)).Err()
			}
			return false, "отдано Python"
		}
		if err != nil {
			if errors.Is(err, tableBusy) {
				s.Log.Warn("действие отклонено: стол занят", "session", p.session)
			} else {
				s.Log.Error("действие стола упало", "session", p.session, "msg_type", act.kind, "err", err)
			}
			ok, failed = false, true
		}
	}
	if ok {
		s.ack(p, msgID, false, true, false)
		if act.after != nil {
			act.after(s)
		}
		fields := act.fields
		if act.extra != nil {
			fields = append(slices.Clone(fields), *act.extra...)
		}
		if len(fields) > 0 {
			// Знак игрока стола не меняет: и Python тогда ничего не пересобирает.
			s.sessionChanged(ctx, p.session, fields)
		}
		return true, ""
	}
	if msgID != "" {
		// Отказ не менял состояние: повтор с тем же id разрешён.
		_ = s.Redis.Del(context.WithoutCancel(ctx), idemKey(p.session, p.user.ID, msgID)).Err()
	}
	s.ack(p, msgID, false, false, failed)
	return true, ""
}

func idemKey(session string, user uuid.UUID, msgID string) string {
	return idemPrefix + session + ":" + user.String() + ":" + msgID
}

// clientMsgID — ws_idempotency.normalize_client_msg_id.
func clientMsgID(raw json.RawMessage) string {
	var v string
	if raw == nil || json.Unmarshal(raw, &v) != nil {
		return ""
	}
	v = strings.TrimSpace(v)
	if v == "" || utf8.RuneCountInString(v) > idemMaxLen {
		return ""
	}
	return v
}

func (s *Server) ack(p *sessionPipe, msgID string, duplicate, ok, failed bool) {
	if msgID == "" {
		return
	}
	raw, _ := json.Marshal(struct {
		MsgType     string `json:"msg_type"`
		ClientMsgID string `json:"client_msg_id"`
		Duplicate   bool   `json:"duplicate"`
		OK          bool   `json:"ok"`
		Failed      bool   `json:"failed"`
	}{"action_ack", msgID, duplicate, ok, failed})
	_ = p.client.write(raw)
}

// sessionChanged — сигнал ядру на Python: стол изменился, зоны пересобрать.
func (s *Server) sessionChanged(ctx context.Context, session string, fields []string) {
	if id, err := uuid.Parse(session); err == nil {
		s.changes.markDirty(id)
	}
	if s.NoPython {
		s.pushSession(ctx, session, fields)
		return
	}
	body, _ := json.Marshal(map[string]any{"session_id": session, "fields": fields})
	if err := s.Redis.Publish(context.WithoutCancel(ctx), SessionChanged, body).Err(); err != nil {
		s.Log.Warn("не удалось оповестить стол о действии", "session", session, "err", err)
	}
}

// actionBase — общие поля SessionActionBase. Что разобрать не вышло, разберёт Python:
// он и ответит отказом так, как отвечал.
func actionBase(b *Body) (role, kind string, ok bool) {
	r, k := b.Str("user_role", false), b.Str("msg_type", false)
	if r == nil || k == nil {
		return "", "", false
	}
	if raw := b.Raw("user_id"); raw != nil && !isNull(raw) {
		if b.UUID("user_id") == nil {
			return "", "", false
		}
	}
	if raw := b.Raw("created_at"); raw != nil && !isNull(raw) {
		// Время клиента ни одно действие не читает: важно только, примет ли его pydantic.
		// Строку ISO он примет; прочее (числа, даты без времени) пусть разбирает Python.
		var v string
		if json.Unmarshal(raw, &v) != nil {
			return "", "", false
		}
		if _, ok := pyDatetime(v); !ok {
			return "", "", false
		}
	}
	return *r, *k, b.Err() == nil
}

func reqUUID(b *Body, name string) (uuid.UUID, bool) {
	raw := b.Raw(name)
	if raw == nil || isNull(raw) {
		return uuid.Nil, false
	}
	id := b.UUID(name)
	if id == nil {
		return uuid.Nil, false
	}
	return *id, true
}

func reqStr(b *Body, name string) (string, bool) {
	if !b.Has(name) {
		return "", false
	}
	v := b.Str(name, false)
	if v == nil {
		return "", false
	}
	return *v, true
}

// parseWallet — MasterWallet* и PlayerWallet* (scheme/session/*/wallet.py).
func parseWallet(b *Body) (wsAction, bool) {
	role, kind, ok := actionBase(b)
	if !ok || role != "master" && role != "player" {
		return wsAction{}, false
	}
	act := wsAction{role: role, kind: kind, fields: []string{"characters"}}
	mv := &walletMove{}
	if !b.Has("amount") || b.Raw("amount") == nil || isNull(b.Raw("amount")) {
		return wsAction{}, false
	}
	mv.amount = b.Int("amount", 0)
	reason := func() bool {
		if !b.Has("reason") {
			return true
		}
		v, ok := reqStr(b, "reason")
		mv.reason = v
		return ok
	}
	good := true
	switch {
	case kind == "wallet_adjust" && role == "master":
		mv.kind = "adjust"
		var a, c bool
		mv.character, a = reqUUID(b, "character_id")
		mv.cur, c = reqStr(b, "currency")
		good = a && c && reason()
	case kind == "wallet_transfer":
		mv.kind = "transfer"
		to, a := reqUUID(b, "to_character_id")
		mv.target = &to
		var c bool
		mv.cur, c = reqStr(b, "currency")
		good = a && c && reason()
		if role == "master" {
			var f bool
			mv.character, f = reqUUID(b, "from_character_id")
			good = good && f
		}
	case kind == "wallet_convert":
		mv.kind = "convert"
		var f, t bool
		mv.from, f = reqStr(b, "from_currency")
		mv.to, t = reqStr(b, "to_currency")
		good = f && t
		if role == "master" {
			var c bool
			mv.character, c = reqUUID(b, "character_id")
			good = good && c
		}
	default:
		return wsAction{}, false
	}
	if !good || b.Err() != nil {
		return wsAction{}, false
	}
	move := *mv
	act.run = func(ctx context.Context, s *Server, w *liveWorld, u User) (bool, error) {
		return s.performWallet(ctx, w, u, move)
	}
	return act, true
}

// errWalletRefused — отказ по правилам: действие не прошло, но стол цел.
var errWalletRefused = errors.New("кошелёк: отказ")

// perform — очередь стола, свежий мир, действие.
func (s *Server) perform(ctx context.Context, sid uuid.UUID, u User, act wsAction) (bool, error) {
	release, err := s.tableQueue(ctx, sid)
	if err != nil {
		return false, err
	}
	defer release()
	w, err := s.loadLive(ctx, sid)
	if err != nil || w == nil {
		return false, err
	}
	return act.run(ctx, s, w, u)
}

// performWallet — SessionWalletManager: проверить людей и персонажей стола, провести движение.
func (s *Server) performWallet(ctx context.Context, w *liveWorld, u User, mv walletMove) (bool, error) {
	mv.user = u.ID
	master := w.master == u.ID
	if !master {
		mine := w.ownCharacter(u.ID)
		if mine == nil {
			return false, nil // «У игрока нет персонажа»
		}
		mv.character = *mine
	}
	in := func(id uuid.UUID) bool { return w.has("player_character", id) }
	switch mv.kind {
	case "adjust":
		if !master || !in(mv.character) {
			return false, nil
		}
	case "transfer":
		if !in(mv.character) || !in(*mv.target) {
			return false, nil
		}
	case "convert":
		if !in(mv.character) {
			return false, nil
		}
	}
	_, err := inTx(ctx, s, func(tx pgx.Tx) (struct{}, error) {
		currencies, err := s.currencies(ctx, tx, w.scenario)
		if err != nil {
			return struct{}{}, err
		}
		if err := applyWallet(ctx, tx, mv, currencies); err != nil {
			var f failure
			if errors.As(err, &f) {
				return struct{}{}, errWalletRefused
			}
			return struct{}{}, err
		}
		return struct{}{}, nil
	})
	if errors.Is(err, errWalletRefused) {
		return false, nil
	}
	return err == nil, err
}

// ownCharacter — первый персонаж игрока (_player_character_ids: character_id его мест).
func (w *liveWorld) ownCharacter(user uuid.UUID) *uuid.UUID {
	for _, p := range w.players {
		if p.user != nil && *p.user == user && len(p.characters) > 0 {
			c := p.characters[len(p.characters)-1]
			return &c
		}
	}
	return nil
}

// tableQueue — очередь одного стола (session_m.writing()): та же блокировка в Redis.
func (s *Server) tableQueue(ctx context.Context, sid uuid.UUID) (func(), error) {
	var launched *uuid.UUID
	if err := s.DB.QueryRow(ctx, `SELECT launched_scenario_id FROM game_session WHERE id = $1`, sid).
		Scan(&launched); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	key := "lock:" + sessionKey(sid, launched)
	token := uuid.NewString()
	if err := s.lock(ctx, key, token); err != nil {
		return nil, err
	}
	return func() {
		done, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := releaseIfMine.Run(done, s.Redis, []string{key}, token).Err(); err != nil {
			s.Log.Warn("не удалось снять блокировку стола", "key", key, "err", err)
		}
	}, nil
}
