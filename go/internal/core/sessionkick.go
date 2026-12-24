package core

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Выгнать игрока и выдать ему персонажа (player_manager.py). Выгнанного Go сам убирает со стола:
// всем его сокетам этой сессии — session_forbidden, затем закрытие, как _drop_from_session.

// sessionHub — открытые сокеты сессий: Go закрывает их сам, когда человека убрали со стола.
type sessionHub struct {
	mu    sync.Mutex
	pipes map[string]map[*sessionPipe]bool
}

func (h *sessionHub) add(p *sessionPipe) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.pipes == nil {
		h.pipes = map[string]map[*sessionPipe]bool{}
	}
	if h.pipes[p.session] == nil {
		h.pipes[p.session] = map[*sessionPipe]bool{}
	}
	h.pipes[p.session][p] = true
}

func (h *sessionHub) remove(p *sessionPipe) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.pipes[p.session], p)
	if len(h.pipes[p.session]) == 0 {
		delete(h.pipes, p.session)
	}
}

// drop — _drop_from_session: сообщение и закрытие (1000) всех сокетов человека в сессии.
// Закрытый сокет к Python снимает у него подписку на изменения.
func (h *sessionHub) drop(session string, user uuid.UUID, message []byte) {
	h.mu.Lock()
	var mine []*sessionPipe
	for p := range h.pipes[session] {
		if p.user.ID == user {
			mine = append(mine, p)
		}
	}
	h.mu.Unlock()
	for _, p := range mine {
		_ = p.client.write(message)
		p.client.close(1000)
		if p.upstream != nil {
			p.upstream.close(1000)
		}
	}
}

// send — сообщение всем сокетам человека в сессии (send_json у Python).
func (h *sessionHub) send(session string, user uuid.UUID, message []byte) {
	h.mu.Lock()
	var mine []*sessionPipe
	for p := range h.pipes[session] {
		if p.user.ID == user {
			mine = append(mine, p)
		}
	}
	h.mu.Unlock()
	for _, p := range mine {
		_ = p.client.write(message)
	}
}

func forbiddenMessage(session, reason string) []byte {
	raw, _ := json.Marshal(struct {
		MsgType   string `json:"msg_type"`
		SessionID string `json:"session_id"`
		Reason    string `json:"reason"`
	}{"session_forbidden", session, reason})
	return raw
}

// docPlayers — игроки документа: id и id человека, по порядку списка.
func (s *Server) docPlayers(ctx context.Context, w *liveWorld) ([]docPlayerRef, error) {
	text, err := s.Redis.Do(ctx, "JSON.GET", sessionKey(w.session, w.launched), ".players").Text()
	if err != nil {
		return nil, err
	}
	var raw []struct {
		ID          any `json:"id"`
		CharacterID any `json:"character_id"`
		User        *struct {
			ID any `json:"id"`
		} `json:"user"`
	}
	if err := json.Unmarshal([]byte(text), &raw); err != nil {
		return nil, err
	}
	out := make([]docPlayerRef, len(raw))
	for i, p := range raw {
		out[i].id, out[i].character = uidOf(p.ID), uidOf(p.CharacterID)
		if p.User != nil {
			out[i].user = uidOf(p.User.ID)
		}
	}
	return out, nil
}

type docPlayerRef struct {
	id, user, character *uuid.UUID
}

func usersOf(list []docPlayerRef) map[uuid.UUID]bool {
	out := map[uuid.UUID]bool{}
	for _, p := range list {
		if p.user != nil {
			out[*p.user] = true
		}
	}
	return out
}

// kickSessionPlayer — master_kick_player: строка игрока удаляется, из списка документа он уходит.
// gone — люди, у которых за столом не осталось ни одного игрока.
func (s *Server) kickSessionPlayer(ctx context.Context, w *liveWorld, player uuid.UUID, gone *[]uuid.UUID) (bool, error) {
	players, err := s.docPlayers(ctx, w)
	if err != nil {
		return false, err
	}
	at := -1
	for i, p := range players {
		if p.id != nil && *p.id == player {
			at = i
			break
		}
	}
	if at < 0 {
		return false, nil
	}
	if _, err := s.DB.Exec(ctx, `DELETE FROM player WHERE id = $1`, player); err != nil {
		return false, err
	}
	// Список игроков Python пишет целиком видом модели: так и здесь, перед первой записью.
	if err := s.canonPlayers(ctx, w); err != nil {
		return false, err
	}
	if err := s.Redis.Do(ctx, "JSON.DEL", sessionKey(w.session, w.launched), fmt.Sprintf(".players[%d]", at)).Err(); err != nil {
		return false, err
	}
	after := usersOf(append(append([]docPlayerRef{}, players[:at]...), players[at+1:]...))
	for u := range usersOf(players) {
		if !after[u] {
			*gone = append(*gone, u)
		}
	}
	return true, nil
}

// assignSessionCharacter — master_assign_character: персонаж сценария игроку, снимок карточки в списке игроков.
func (s *Server) assignSessionCharacter(ctx context.Context, w *liveWorld, player, character uuid.UUID, extra *[]string) (bool, error) {
	players, err := s.docPlayers(ctx, w)
	if err != nil {
		return false, err
	}
	at := -1
	for i, p := range players {
		if p.id != nil && *p.id == player {
			at = i
		}
	}
	if at < 0 {
		return false, nil
	}
	for i, p := range players {
		if i != at && p.character != nil && *p.character == character {
			return false, nil // персонаж уже у другого игрока
		}
	}
	if !w.has("player_character", character) {
		return false, nil
	}
	c, err := s.characterIn(ctx, s.DB, inScenarioHero, w.scenario, character, missing)
	if err != nil {
		return false, err
	}
	body, err := json.Marshal(innerCharacterOf(c))
	if err != nil {
		return false, err
	}
	text := string(body)
	snapshot := parseOrdered(&text)
	if snapshot == nil {
		return false, fmt.Errorf("снимок персонажа не объект")
	}
	captured, _ := json.Marshal(pyIso(time.Now(), true))
	snapshot = snapshot.with("captured_at", json.RawMessage(captured))
	snapText, err := json.Marshal(snapshot)
	if err != nil {
		return false, err
	}
	old := players[at].character
	if old != nil && *old != character {
		// _remove_character_from_scenes: сцены пишутся, только если персонаж где-то стоял.
		if _, err := s.runScenes(ctx, w, func(ctx context.Context, sw *sceneWork) (bool, error) {
			changed := false
			for _, sc := range sw.scenes {
				if sc.removeCharacter(*old) {
					changed = true
				}
			}
			return changed, nil
		}, extra); err != nil {
			return false, err
		}
	}
	if _, err := s.DB.Exec(ctx, `UPDATE player SET character_id = $2, character_source_type = 'scenario',
			character_snapshot = $3::text::json WHERE id = $1`, player, character, string(snapText)); err != nil {
		return false, err
	}
	if err := s.canonPlayers(ctx, w); err != nil {
		return false, err
	}
	key, path := sessionKey(w.session, w.launched), fmt.Sprintf(".players[%d]", at)
	id, _ := json.Marshal(character.String())
	for _, f := range []struct{ field, value string }{{"character_id", string(id)}, {"character", string(snapText)},
		{"character_snapshot", string(snapText)}, {"character_source_type", `"scenario"`}} {
		if err := s.Redis.Do(ctx, "JSON.SET", key, path+"."+f.field, f.value).Err(); err != nil {
			return false, err
		}
	}
	// journal_objects: свой персонаж виден игроку целиком, прежний — уже чужой.
	_, err = inTx(ctx, s, func(tx pgx.Tx) (bool, error) {
		for _, c := range []*uuid.UUID{&character, old} {
			if c == nil {
				continue
			}
			if _, err := tx.Exec(ctx, `INSERT INTO object_change (object_type, object_id, version, op, session_id, changed_at)
				VALUES ('player_character', $1, 0, 'updated', $2, now())`, *c, w.session); err != nil {
				return false, err
			}
		}
		return true, nil
	})
	return true, err
}
