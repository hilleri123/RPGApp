package core

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sort"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/redis/go-redis/v9"
)

// Конец игры и удаление сессии — POST /session/{id}/finish и DELETE /session/{id}
// (routes/websocket/session.py, SessionManager.finish_session). Итог персонажа ложится в строку
// игрока, заявка игрока смотрит на ту же строку персонажа, у кампании сохраняется перенос,
// сервису transcript — событие в outbox_event той же транзакцией. В RabbitMQ его отправляет
// outbox.go: раз в 5 секунд и сразу после финиша.
//
// Старую игру не на запущенном сценарии (пул заявок снимается со сценария) можно только закрыть
// без итогов (forced): иначе 409 errOldGame.

func (s *Server) sessionFinishRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /session/{session_id}/finish", s.finishSession)
	mux.HandleFunc("DELETE /session/{session_id}", s.deleteSession)
}

var (
	sessionNotFound = failure{status: http.StatusNotFound, detail: "session not found"}
	cannotFinish    = failure{status: http.StatusBadRequest, detail: "cannot finish session"}
)

// canonicalSession — id сессии из пути, если Python понял бы его так же.
func canonicalSession(r *http.Request) (uuid.UUID, bool) {
	raw := r.PathValue("session_id")
	id, err := uuid.Parse(raw)
	return id, err == nil && id.String() == raw
}

// finishPayload — FinishSessionPayload: объект, флаги — bool у pydantic в нестрогом режиме
// ("yes" и 1 — да), null им не годится. Ошибка — 422, как у FastAPI.
func finishPayload(raw []byte) (forced, closeLaunched bool, err error) {
	b, err := modelBody(raw)
	if err != nil {
		return false, false, err
	}
	flag := func(name string) bool {
		if v := b.Raw(name); v != nil && isNull(v) {
			b.bad(name, "bool_type", "Input should be a valid boolean")
			return false
		}
		v := b.LaxBool(name)
		return v != nil && *v
	}
	forced, closeLaunched = flag("forced"), flag("close_launched_scenario")
	return forced, closeLaunched, b.Err()
}

// liveMaster — мир сессии есть в Redis и id его мастера (sm.session_exists, sm.is_master).
// known=false — мастер записан так, что разбирать его должен Python.
func (s *Server) liveMaster(ctx context.Context, sid uuid.UUID) (launched *uuid.UUID, exists bool, master uuid.UUID, known bool, err error) {
	if err = s.DB.QueryRow(ctx, `SELECT launched_scenario_id FROM game_session WHERE id = $1`, sid).
		Scan(&launched); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return
	}
	err = nil
	key := sessionKey(sid, launched)
	n, err := s.Redis.Exists(ctx, key).Result()
	if err != nil || n == 0 {
		return
	}
	exists = true
	raw, err := s.Redis.Do(ctx, "JSON.GET", key, "$.master").Text()
	if errors.Is(err, redis.Nil) {
		return launched, true, uuid.Nil, false, nil
	}
	if err != nil {
		return
	}
	var found []struct {
		ID any `json:"id"`
	}
	if decodeNumbers([]byte(raw), &found) == nil && len(found) == 1 {
		if id := uidOf(found[0].ID); id != nil {
			return launched, true, *id, true, nil
		}
	}
	return launched, true, uuid.Nil, false, nil
}

// errOldGame — старая игра не на запущенном сценарии: её финиш с итогами умел только Python.
var errOldGame = errors.New("старая игра не на запущенном сценарии")

func (s *Server) finishSession(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxBody))
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	// id другого вида (заглавные, без дефисов) читается как обычный.
	sid, _ := canonicalSession(r)
	_, notID := uuid.Parse(r.PathValue("session_id"))
	// Как FastAPI: сначала вход, потом тело.
	u, err := s.Who(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	forced, closeLaunched, err := finishPayload(raw)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	if notID != nil {
		pythonCrash(w) // ensure_manager у Python падает на id не из uuid
		return
	}
	ctx := r.Context()
	_, exists, master, known, err := s.liveMaster(ctx, sid)
	switch {
	case err != nil:
		s.answer(w, r, nil, err)
		return
	case !exists:
		s.answer(w, r, nil, sessionNotFound)
		return
	case !known:
		s.brokenData(w, r, "мастер стола", "session", sid)
		return
	case master != u.ID:
		s.answer(w, r, nil, failure{status: http.StatusForbidden, detail: "only master can finish session"})
		return
	}
	// Пробная игра (testtable.go) итогов не оставляет: стирается целиком.
	if test, err := s.isTestGame(ctx, sid); err != nil || test {
		if test {
			err = s.dropTest(ctx, sid, u.ID)
		}
		s.answer(w, r, ordered{}.set("status", "finished").set("forced", forced), err)
		return
	}
	release, err := s.tableQueue(ctx, sid)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	ok, campaign, err := s.finishGame(ctx, sid, u, forced, closeLaunched)
	release()
	if errors.Is(err, errOldGame) {
		s.answer(w, r, nil, failure{status: http.StatusConflict,
			detail: "Игра идёт не по запущенному сценарию: такую можно только закрыть без итогов (forced)"})
		return
	}
	if errors.Is(err, errHandOff) {
		s.brokenData(w, r, "стол или итог персонажа", "session", sid)
		return
	}
	if err == nil && !ok {
		err = cannotFinish
	}
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	// Игроки узнают о конце сразу, а не на переподключении; мастер идёт по ответу.
	s.sayFinished(sid, u.ID)
	body := ordered{}.set("status", "finished").set("forced", forced)
	if campaign != nil {
		body = body.set("campaign", campaign)
	}
	s.answer(w, r, body, nil)
}

// sayFinished — всем окнам стола, кроме окон except: игра кончилась, сокет закрыт.
func (s *Server) sayFinished(sid, except uuid.UUID) {
	message, _ := json.Marshal(ordered{}.set("msg_type", "session_finished").set("session_id", sid.String()))
	for _, user := range s.sessions.users(sid.String()) {
		if user != except {
			s.sessions.drop(sid.String(), user, message)
		}
	}
}

// users — люди с открытым сокетом этой сессии (active_connections у Python).
func (h *sessionHub) users(session string) []uuid.UUID {
	h.mu.Lock()
	defer h.mu.Unlock()
	seen := map[uuid.UUID]bool{}
	var out []uuid.UUID
	for p := range h.pipes[session] {
		if !seen[p.user.ID] {
			seen[p.user.ID] = true
			out = append(out, p.user.ID)
		}
	}
	return out
}

// campaignFinish — CampaignSessionFinishOut.
type campaignFinish struct {
	OK                bool      `json:"ok"`
	CampaignID        uuid.UUID `json:"campaign_id"`
	FinishedStepIndex int       `json:"finished_step_index"`
	NextStepIndex     *int      `json:"next_step_index"`
	HasNext           bool      `json:"has_next"`
	CarryoverSaved    bool      `json:"carryover_saved"`
}

type finishedSeat struct {
	id        uuid.UUID
	user      *uuid.UUID
	character *uuid.UUID
	color     *string
	result    *otree // итог персонажа; nil — записывать нечего
}

// livePlayerDoc — игрок из мира в Redis, как его видит inner.players.
type livePlayerDoc struct {
	ID   any `json:"id"`
	User *struct {
		ID any `json:"id"`
	} `json:"user"`
	Color       any             `json:"color"`
	CharacterID any             `json:"character_id"`
	Character   json.RawMessage `json:"character"`
}

func (s *Server) livePlayers(ctx context.Context, key string) ([]livePlayerDoc, error) {
	raw, err := s.Redis.Do(ctx, "JSON.GET", key, "$.players").Text()
	if errors.Is(err, redis.Nil) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var found [][]livePlayerDoc
	if err := json.Unmarshal([]byte(raw), &found); err != nil || len(found) == 0 {
		return nil, err
	}
	return found[0], nil
}

// withOrderedData — тело объекта, у которого data идёт в порядке ключей строки в базе, как dict у Python.
func withOrderedData(body any, data *string) (*otree, error) {
	t, err := treeValue(body)
	if err != nil || data == nil {
		return t, err
	}
	if d, err := parseTree([]byte(*data)); err == nil && d.isObject() {
		t.set("data", d)
	}
	return t, nil
}

// innerHero — персонаж из inner.characters: тело, как его отдаёт get_inner.
func (s *Server) innerHero(ctx context.Context, w *liveWorld, id uuid.UUID) (*otree, error) {
	if !w.has("player_character", id) {
		return nil, nil
	}
	c, err := s.characterIn(ctx, s.DB, inScenarioHero, w.scenario, id, missing)
	if errors.Is(err, missing) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var data *string
	if err := s.DB.QueryRow(ctx, `SELECT data::text FROM player_character WHERE id = $1`, id).Scan(&data); err != nil {
		return nil, err
	}
	return withOrderedData(innerCharacterOf(c), data)
}

func rawTree(raw json.RawMessage) *otree {
	if len(raw) == 0 {
		return nil
	}
	t, err := parseTree(raw)
	if err != nil || t.isNull() {
		return nil
	}
	return t
}

// finishGame — finish_session: ok=false — не мастер или игры нет в базе.
func (s *Server) finishGame(ctx context.Context, sid uuid.UUID, u User, forced, closeLaunched bool) (bool, *campaignFinish, error) {
	w, err := s.loadLive(ctx, sid)
	if err != nil {
		return false, nil, err
	}
	if w == nil {
		return false, nil, errHandOff
	}
	if w.master != u.ID {
		return false, nil, nil
	}
	var active bool
	var scenario, campaign *uuid.UUID
	var step *int
	var name *string
	err = s.DB.QueryRow(ctx, `SELECT coalesce(is_active, false), scenario_id, campaign_id, campaign_step_index, name
		FROM game_session WHERE id = $1`, sid).Scan(&active, &scenario, &campaign, &step, &name)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil, nil
	}
	if err != nil {
		return false, nil, err
	}
	key := sessionKey(sid, w.launched)
	if !active {
		// Подход, оставленный прошлым финишем привязанным, всё равно отпускаем.
		return true, nil, s.releaseApproach(ctx, sid, w.launched)
	}
	rule := w.rule
	if rule == "" && scenario != nil {
		var r *string
		if err := s.DB.QueryRow(ctx, `SELECT rule_id_str FROM scenario WHERE id = $1`, *scenario).Scan(&r); err != nil &&
			!errors.Is(err, pgx.ErrNoRows) {
			return false, nil, err
		}
		rule = orDefault(r, "")
	}
	if !forced && scenario != nil {
		var snapshot bool
		err := s.DB.QueryRow(ctx, `SELECT coalesce(is_session_snapshot, false) FROM scenario WHERE id = $1`, *scenario).Scan(&snapshot)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return false, nil, err
		}
		if !snapshot {
			return false, nil, errOldGame // detach_application_pool_from_scenario умел только Python
		}
	}

	docs, err := s.livePlayers(ctx, key)
	if err != nil {
		return false, nil, err
	}
	byID := map[uuid.UUID]livePlayerDoc{}
	for _, d := range docs {
		if id := uidOf(d.ID); id != nil {
			byID[*id] = d // как dict у Python: последний с этим id
		}
	}
	heroes := map[uuid.UUID]*otree{}
	hero := func(id uuid.UUID) (*otree, error) {
		if t, ok := heroes[id]; ok {
			return t, nil
		}
		t, err := s.innerHero(ctx, w, id)
		heroes[id] = t
		return t, err
	}

	rows, err := s.DB.Query(ctx, `SELECT id, user_id, character_id, color, character_snapshot::text FROM player
		WHERE game_session_id = $1`, sid)
	if err != nil {
		return false, nil, err
	}
	var seats []finishedSeat
	var snapshots []*string
	for rows.Next() {
		var f finishedSeat
		var snap *string
		if err := rows.Scan(&f.id, &f.user, &f.character, &f.color, &snap); err != nil {
			rows.Close()
			return false, nil, err
		}
		seats = append(seats, f)
		snapshots = append(snapshots, snap)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return false, nil, err
	}
	for i := range seats {
		f := &seats[i]
		doc, inner := byID[f.id]
		if f.character != nil {
			if f.result, err = hero(*f.character); err != nil {
				return false, nil, err
			}
		}
		if f.result == nil && inner {
			f.result = rawTree(doc.Character)
		}
		if f.result == nil && snapshots[i] != nil && rawTruthy(json.RawMessage(*snapshots[i])) {
			f.result = rawTree(json.RawMessage(*snapshots[i]))
		}
		if inner {
			if c, ok := doc.Color.(string); ok && c != "" {
				f.color = &c
			}
		}
		remembered := !forced && f.user != nil && f.character != nil
		if remembered && f.result != nil && !f.result.isObject() {
			return false, nil, errHandOff // у Python src.get упадёт: пусть падает он
		}
	}

	var carry *otree
	if campaign != nil && !forced {
		if carry, err = s.carryoverOf(ctx, w, docs, hero); err != nil {
			return false, nil, err
		}
	}

	var out *campaignFinish
	_, err = inTx(ctx, s, func(tx pgx.Tx) (struct{}, error) {
		for _, f := range seats {
			if f.result != nil {
				text, _ := json.Marshal(f.result)
				if _, err := tx.Exec(ctx, `UPDATE player SET finished_with_character_data = $2::text::json WHERE id = $1`,
					f.id, string(text)); err != nil {
					return struct{}{}, err
				}
			}
			if forced || f.user == nil || f.character == nil {
				continue
			}
			if err := rememberPlayed(ctx, tx, w.launched, *f.user, *f.character, f.color, f.result, rule, sid, f.id, name); err != nil {
				return struct{}{}, err
			}
		}
		if carry != nil {
			at := 0
			if step != nil {
				at = *step
			}
			done, err := saveCarryover(ctx, tx, *campaign, carry, at)
			if err != nil {
				return struct{}{}, err
			}
			out = done
		}
		status, event := "finished_ok", "session.finished"
		if forced {
			status, event = "finished_forced", "session.interrupted"
		}
		if _, err := tx.Exec(ctx, `UPDATE game_session SET is_active = false, status = $2::gamesessionstatus,
			finished_at = now() WHERE id = $1`, sid, status); err != nil {
			return struct{}{}, err
		}
		// Дальше — дело сервиса transcript: собрать итоги или стереть запись прерванной игры.
		_, err := tx.Exec(ctx, `INSERT INTO outbox_event (event, session_id) VALUES ($1, $2)`, event, sid)
		return struct{}{}, err
	})
	if err != nil {
		return false, nil, err
	}
	s.Outbox.Wake()
	if w.launched != nil && closeLaunched {
		return true, out, s.closeLaunchedAfterFinish(ctx, *w.launched)
	}
	return true, out, s.releaseApproach(ctx, sid, w.launched)
}

// releaseApproach — release_approach_runtime: мир запущенного сценария остаётся до следующего
// подхода, без игроков, наблюдателей и ходов. Игра без запущенного сценария стирается целиком.
func (s *Server) releaseApproach(ctx context.Context, sid uuid.UUID, launched *uuid.UUID) error {
	if launched == nil {
		return s.Redis.Del(ctx, sessionKey(sid, nil)).Err()
	}
	key := sessionKey(sid, launched)
	raw, err := s.Redis.Do(ctx, "JSON.GET", key, "$.approach_session_id", "$.id").Text()
	if errors.Is(err, redis.Nil) || raw == "" {
		return nil
	}
	if err != nil {
		return err
	}
	var found map[string][]any
	if json.Unmarshal([]byte(raw), &found) != nil {
		return nil
	}
	current := func(path string) *uuid.UUID {
		if list := found[path]; len(list) == 1 {
			return uidOf(list[0])
		}
		return nil
	}
	at := current("$.approach_session_id")
	if at == nil {
		at = current("$.id")
	}
	if at == nil || *at != sid {
		return nil
	}
	_, err = s.Redis.TxPipelined(ctx, func(p redis.Pipeliner) error {
		for path, value := range map[string]string{"$.players": "[]", "$.approach_session_id": "null",
			"$.observers": "[]", "$.actions": "[]"} {
			p.Do(ctx, "JSON.SET", key, path, value)
		}
		return nil
	})
	return err
}

// closeLaunchedAfterFinish — close_launched_scenario: копия больше не играется.
func (s *Server) closeLaunchedAfterFinish(ctx context.Context, launched uuid.UUID) error {
	var exists bool
	if err := s.DB.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM scenario WHERE id = $1)`, launched).Scan(&exists); err != nil || !exists {
		return err
	}
	active, err := s.closeLostApproaches(ctx, launched)
	if err != nil {
		return err
	}
	if active != nil {
		return errors.New("launched scenario " + launched.String() + " already has active approach " + active.String())
	}
	if _, err := s.DB.Exec(ctx, `UPDATE scenario SET lifecycle_status = 'closed' WHERE id = $1`, launched); err != nil {
		return err
	}
	return s.Redis.Del(ctx, "launched:"+launched.String()).Err()
}

// rememberPlayed — remember_played_character: персонаж становится версией игрока, заявка повторяет
// его итог и запоминает игру в истории, следующий подход подставит его и цвет.
func rememberPlayed(ctx context.Context, tx pgx.Tx, launched *uuid.UUID, user, character uuid.UUID, color *string,
	result *otree, rule string, sid, player uuid.UUID, sessionName *string) error {
	var name, shortDesc, story, tags, data, icon, img *string
	err := tx.QueryRow(ctx, `SELECT name, short_desc, story, tags::text, data::text, icon_url, img_url
		FROM player_character WHERE id = $1`, character).Scan(&name, &shortDesc, &story, &tags, &data, &icon, &img)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if launched != nil {
		if _, err := tx.Exec(ctx, `UPDATE player_character SET bound_user_id = NULL WHERE bound_user_id = $2 AND id <> $3
			AND id IN (SELECT character_id FROM character_scenario WHERE scenario_id = $1)`, *launched, user, character); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE player_character SET bound_user_id = $2 WHERE id = $1`, character, user); err != nil {
		return err
	}
	if launched != nil {
		if _, err := tx.Exec(ctx, `UPDATE launched_scenario_player SET character_id = NULL
			WHERE launched_scenario_id = $1 AND character_id = $2 AND user_id <> $3`, *launched, character, user); err != nil {
			return err
		}
	}

	app, appData, err := characterApplication(ctx, tx, character)
	if err != nil {
		return err
	}
	if app == nil {
		id := uuid.New()
		app = &id
		if _, err := tx.Exec(ctx, `INSERT INTO character_application (id, user_id, rule_id_str, name, status, source_kind,
				source_session_id, source_player_id, is_result_snapshot, player_character_id, created_at, updated_at)
			VALUES ($1, $2, $3, $4, 'approved', 'session_result', $5, $6, true, $7, now(), now())`,
			id, user, rule, orDefault(name, "Безымянный персонаж"), sid, player, character); err != nil {
			return err
		}
	}

	// _character_fields: итог персонажа, а чего в нём нет — из строки персонажа.
	src := result
	if src == nil {
		src = emptyObject()
	}
	text := func(key string, fallback *string) (any, error) {
		v := src.get(key)
		if v == nil {
			return fallback, nil
		}
		return v, nil
	}
	fields := map[string]any{}
	for _, f := range []struct {
		key      string
		fallback *string
	}{{"short_desc", shortDesc}, {"story", story}, {"icon_url", icon}, {"img_url", img}} {
		fields[f.key], _ = text(f.key, f.fallback)
	}
	title := any(orDefault(name, "Безымянный персонаж"))
	if v := src.get("name"); v != nil && truthy(v.value()) {
		title = v
	}
	var tagsOut any = rawTree(json.RawMessage(orDefault(tags, "[]")))
	if tagsOut.(*otree) == nil {
		tagsOut = []any{}
	}
	if v := src.get("tags"); v != nil && !v.isNull() {
		tagsOut = v
	}
	body := src.get("data")
	if !body.isObject() {
		body = rawTree(json.RawMessage(orDefault(data, "{}")))
		if !body.isObject() {
			body = emptyObject()
		}
	}
	body, err = parseTree(mustJSON(body)) // своя копия: итог персонажа пишется и в строку игрока
	if err != nil {
		return err
	}
	history := &otree{kind: '[', arr: []*otree{}}
	if appData != nil {
		if old, err := parseTree([]byte(*appData)); err == nil && old.isObject() {
			if list := old.get("_history"); list != nil && list.kind == '[' {
				history.arr = append(history.arr, list.arr...)
			}
		}
	}
	entry, err := treeValue(ordered{}.set("kind", "session_result").set("session_id", sid.String()).
		set("player_id", player.String()).set("session_name", sessionName))
	if err != nil {
		return err
	}
	history.arr = append(history.arr, entry)
	body.set("_history", history)

	_, err = tx.Exec(ctx, `UPDATE character_application SET user_id = $2, rule_id_str = coalesce(nullif($3::text, ''), rule_id_str),
			source_kind = 'session_result', source_session_id = $4, source_player_id = $5, is_result_snapshot = true,
			name = $6::text::json #>> '{}', short_desc = $7::text::json #>> '{}', story = $8::text::json #>> '{}',
			tags = $9::text::json, data = $10::text::json, icon_url = $11::text::json #>> '{}', img_url = $12::text::json #>> '{}',
			player_character_id = $13, status = 'approved', updated_at = clock_timestamp()
		WHERE id = $1`,
		*app, user, rule, sid, player, string(mustJSON(title)), string(mustJSON(fields["short_desc"])),
		string(mustJSON(fields["story"])), string(mustJSON(tagsOut)), string(mustJSON(body)),
		string(mustJSON(fields["icon_url"])), string(mustJSON(fields["img_url"])), character)
	if err != nil {
		return err
	}
	if launched == nil {
		return nil
	}
	_, err = tx.Exec(ctx, `INSERT INTO launched_scenario_player (id, launched_scenario_id, user_id, character_id, color)
		VALUES ($1, $2, $3, $4, coalesce(nullif($5::text, ''), '#ffffff'))
		ON CONFLICT (launched_scenario_id, user_id) DO UPDATE SET character_id = EXCLUDED.character_id,
			color = CASE WHEN coalesce($5::text, '') = '' THEN launched_scenario_player.color ELSE EXCLUDED.color END`,
		uuid.New(), *launched, user, character, color)
	return err
}

func mustJSON(v any) []byte {
	raw, err := json.Marshal(v)
	if err != nil {
		return []byte("null")
	}
	return raw
}

// characterApplication — _application_for_character: заявка, что смотрит на персонажа, или старая
// заявка с его id без ссылки.
func characterApplication(ctx context.Context, tx pgx.Tx, character uuid.UUID) (*uuid.UUID, *string, error) {
	rows, err := tx.Query(ctx, `SELECT id, data::text FROM character_application WHERE player_character_id = $1 LIMIT 2`, character)
	if err != nil {
		return nil, nil, err
	}
	var ids []uuid.UUID
	var datas []*string
	for rows.Next() {
		var id uuid.UUID
		var d *string
		if err := rows.Scan(&id, &d); err != nil {
			rows.Close()
			return nil, nil, err
		}
		ids, datas = append(ids, id), append(datas, d)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	switch len(ids) {
	case 1:
		return &ids[0], datas[0], nil
	case 0:
	default:
		return nil, nil, errors.New("у персонажа " + character.String() + " несколько заявок")
	}
	var id uuid.UUID
	var d *string
	err = tx.QueryRow(ctx, `SELECT id, data::text FROM character_application WHERE id = $1 AND player_character_id IS NULL`,
		character).Scan(&id, &d)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	return &id, d, nil
}

// carryoverOf — export_carryover_from_inner: персонажи игроков, НПС и свободные предметы
// без тега campaign_skip.
func (s *Server) carryoverOf(ctx context.Context, w *liveWorld, docs []livePlayerDoc,
	hero func(uuid.UUID) (*otree, error)) (*otree, error) {
	byUser := emptyObject()
	users := map[string]bool{}
	for _, d := range docs {
		if d.User == nil {
			continue
		}
		user := uidOf(d.User.ID)
		if user == nil {
			continue
		}
		users[user.String()] = true
		var ch *otree
		if c := uidOf(d.CharacterID); c != nil {
			t, err := hero(*c)
			if err != nil {
				return nil, err
			}
			ch = t
		}
		if ch == nil {
			ch = rawTree(d.Character)
		}
		if ch != nil {
			byUser.set(user.String(), ch)
		}
	}
	ids := make([]string, 0, len(users))
	for id := range users {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	skip := func(tags []string) bool {
		for _, t := range tags {
			if t == "campaign_skip" {
				return true
			}
		}
		return false
	}
	npcs := []any{}
	for _, id := range w.ids["npc"] {
		n, err := s.npcIn(ctx, s.DB, "scenario_id = $2", w.scenario, id, missing)
		if errors.Is(err, missing) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if skip(n.Tags) {
			continue
		}
		n.CardVersion = nil
		var data *string
		if err := s.DB.QueryRow(ctx, `SELECT data::text FROM npc WHERE id = $1`, id).Scan(&data); err != nil {
			return nil, err
		}
		t, err := withOrderedData(n, data)
		if err != nil {
			return nil, err
		}
		npcs = append(npcs, t)
	}
	items := []any{}
	for _, id := range w.ids["game_item"] {
		it, err := s.itemIn(ctx, s.DB, "scenario_id = $2", w.scenario, id, missing)
		if errors.Is(err, missing) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if skip(it.Tags) {
			continue
		}
		it.CardVersion = nil
		var data *string
		if err := s.DB.QueryRow(ctx, `SELECT data::text FROM game_item WHERE id = $1`, id).Scan(&data); err != nil {
			return nil, err
		}
		t, err := withOrderedData(it, data)
		if err != nil {
			return nil, err
		}
		items = append(items, t)
	}
	return treeValue(ordered{}.set("version", 2).set("player_user_ids", ids).
		set("characters_by_user", byUser).set("npcs", npcs).set("items", items))
}

// saveCarryover — save_campaign_carryover: перенос в кампанию и шаг вперёд.
func saveCarryover(ctx context.Context, tx pgx.Tx, campaign uuid.UUID, carry *otree, finished int) (*campaignFinish, error) {
	var links int
	var found bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM campaign WHERE id = $1),
		(SELECT count(*) FROM campaign_scenario WHERE campaign_id = $1)`, campaign).Scan(&found, &links); err != nil {
		return nil, err
	}
	if !found {
		return nil, errors.New("campaign not found")
	}
	next := finished + 1
	if _, err := tx.Exec(ctx, `UPDATE campaign SET carryover_state = $2::text::json, updated_at = now(),
		current_step_index = $3 WHERE id = $1`, campaign, string(mustJSON(carry)), min(next, links)); err != nil {
		return nil, err
	}
	out := &campaignFinish{OK: true, CampaignID: campaign, FinishedStepIndex: finished, HasNext: next < links,
		CarryoverSaved: true}
	if out.HasNext {
		out.NextStepIndex = &next
	}
	return out, nil
}

// deleteSession — DELETE /session/{id}: рабочие строки стола и мир в Redis. Строку игры не трогает,
// как и Python. id другого вида (заглавные, без дефисов) читается как обычный.
func (s *Server) deleteSession(w http.ResponseWriter, r *http.Request) {
	sid, _ := canonicalSession(r)
	_, notID := uuid.Parse(r.PathValue("session_id"))
	u, err := s.Who(w, r)
	if err != nil {
		s.answer(w, r, nil, err)
		return
	}
	if notID != nil {
		pythonCrash(w) // ensure_manager у Python падает на id не из uuid
		return
	}
	ctx := r.Context()
	launched, exists, master, known, err := s.liveMaster(ctx, sid)
	switch {
	case err != nil:
		s.answer(w, r, nil, err)
		return
	case !exists:
		s.answer(w, r, nil, sessionNotFound)
		return
	case !known:
		s.brokenData(w, r, "мастер стола", "session", sid)
		return
	case master != u.ID:
		s.answer(w, r, nil, failure{status: http.StatusForbidden, detail: "only master can delete session"})
		return
	}
	if test, err := s.isTestGame(ctx, sid); err != nil || test {
		if test {
			err = s.dropTest(ctx, sid, u.ID)
		}
		s.answer(w, r, map[string]string{"status": "deleted"}, err)
		return
	}
	_, err = inTx(ctx, s, func(tx pgx.Tx) (struct{}, error) {
		for _, table := range []string{"session_scene", "session_map_overlay", "session_action", "session_audio_queue",
			"session_log_line"} {
			if _, err := tx.Exec(ctx, `DELETE FROM `+table+` WHERE session_id = $1`, sid); err != nil {
				return struct{}{}, err
			}
		}
		_, err := tx.Exec(ctx, closeApproachSQL, sid)
		return struct{}{}, err
	})
	if err == nil {
		err = s.Redis.Del(ctx, sessionKey(sid, launched)).Err()
	}
	s.answer(w, r, map[string]string{"status": "deleted"}, err)
}
