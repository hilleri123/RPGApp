package core

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Ходы по правилам в сцене (action_manager.py). Здесь — отмена хода: мастер отменяет любой,
// начавший — пока ход не бросил кубы и не изменил игру (action_cancel_policy.py).

func parseTurnAction(b *Body) (wsAction, bool) {
	role, kind, ok := actionBase(b)
	if !ok || role != "master" && role != "player" {
		return wsAction{}, false
	}
	if kind == "run_scene_action" {
		scene, okScene := reqUUID(b, "scene_id")
		key, okKey := reqStr(b, "action_key")
		if !okScene || !okKey || b.Err() != nil {
			return wsAction{}, false
		}
		return wsAction{role: role, kind: kind, fields: []string{"actions"}, runtime: true, scenes: true,
			run: func(ctx context.Context, s *Server, w *liveWorld, u User) (bool, error) {
				return s.startTurn(ctx, w, u.ID, scene, key)
			}}, true
	}
	if kind == "submit_action_step" || kind == "patch_action_step" {
		return parseTurnStep(b, role, kind)
	}
	if kind != "cancel_action_step" {
		return wsAction{}, false
	}
	id, okID := reqUUID(b, "action_id")
	if !okID || b.Err() != nil {
		return wsAction{}, false
	}
	return wsAction{role: role, kind: kind, fields: []string{"actions"}, runtime: true,
		run: func(ctx context.Context, s *Server, w *liveWorld, u User) (bool, error) {
			return s.cancelTurn(ctx, w, u.ID, id)
		}}, true
}

func isNumber(v any) (float64, bool) {
	switch x := v.(type) {
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	case float64:
		return x, true
	}
	return 0, false
}

// turnLocked — action_progress_locks_initiator: кубы брошены или игра уже изменена.
func turnLocked(status string, sessionPatch any, workflow map[string]any) bool {
	if status == "completed" || status == "canceled" || truthy(sessionPatch) {
		return true
	}
	entry := asMap(asMap(workflow["context"])["entry"])
	roll := asMap(entry["roll"])
	dice, _ := roll["dice"].([]any)
	hasDice := len(dice) > 0
	if total, ok := isNumber(roll["total"]); hasDice || ok && total != 0 || truthy(roll["outcome"]) {
		return true
	}
	if truthy(roll["roll_seed"]) && (truthy(roll["result_text"]) || hasDice) {
		return true
	}
	claims, _ := entry["damage_claims"].([]any)
	for _, c := range claims {
		if truthy(asMap(c)["rolled"]) {
			return true
		}
	}
	stageData := asMap(workflow["stageData"])
	manifest := asMap(asMap(stageData["stages"])["perform_move.change_manifest"])
	lines, _ := manifest["lines"].([]any)
	for _, l := range lines {
		if truthy(asMap(asMap(l)["payload"])["rolled"]) {
			return true
		}
	}
	for _, v := range stageData {
		stage := asMap(v)
		if d, _ := stage["dice"].([]any); len(d) > 0 && truthy(stage["roll_seed"]) {
			return true
		}
	}
	return false
}

// cancelTurn — cancel_action.
func (s *Server) cancelTurn(ctx context.Context, w *liveWorld, user, id uuid.UUID) (bool, error) {
	return inTx(ctx, s, func(tx pgx.Tx) (bool, error) {
		list, err := loadRows(ctx, tx, "session_action", w.session)
		if err != nil {
			return false, err
		}
		at := -1
		for i, a := range list {
			if rid, ok := a.rowID("id"); ok && rid == id {
				at = i
				break
			}
		}
		if at < 0 {
			return false, nil
		}
		a := actionRecord(list[at])
		var status string
		_ = json.Unmarshal(a.get("status"), &status)
		if status == "canceled" {
			return true, nil // уже отменён: «да», ничего не пишется
		}
		var workflow map[string]any
		_ = decodeNumbers(a.get("workflow"), &workflow)
		var sessionPatch any
		_ = decodeNumbers(a.get("sessionPatch"), &sessionPatch)
		if user != w.master {
			var parts struct {
				Initiator any `json:"initiatorUserId"`
			}
			_ = json.Unmarshal(a.get("participants"), &parts)
			if init := uidOf(parts.Initiator); init == nil || *init != user || turnLocked(status, sessionPatch, workflow) {
				return false, nil
			}
		}
		text := string(a.get("workflow"))
		wf := parseOrdered(&text)
		if wf == nil {
			wf = ordered{}
		}
		wf = wf.with("status", json.RawMessage(`"canceled"`))
		wfRaw, err := json.Marshal(wf)
		if err != nil {
			return false, err
		}
		// Ключи по алфавиту совпадают с порядком Python: at, issues; byUserId, reason.
		lastError, _ := json.Marshal(map[string]any{"at": "cancel",
			"issues": []any{map[string]any{"byUserId": user.String(), "reason": ""}}})
		a = a.with("status", json.RawMessage(`"canceled"`)).with("workflow", wfRaw).
			with("participantIds", json.RawMessage("[]")).with("lastError", lastError)
		return true, s.saveActions(ctx, tx, w.session, func(all []ordered) ([]ordered, bool) {
			all[at] = a
			return all, true
		})
	})
}

// turnPayload — ActionContext: сцена для правил, игроки и кто за какого персонажа.
func (s *Server) turnPayload(ctx context.Context, w *liveWorld, scene *sceneInner, key string, actor uuid.UUID,
	participants, workflow json.RawMessage, input any) (map[string]any, error) {
	raw, err := json.Marshal(scene)
	if err != nil {
		return nil, err
	}
	var body map[string]any
	if err := decodeNumbers(raw, &body); err != nil {
		return nil, err
	}
	p := &projector{s: s, w: w, user: w.master, master: true}
	sceneCtx, err := p.sceneContext(ctx, body)
	if err != nil {
		return nil, err
	}
	text, err := s.Redis.Do(ctx, "JSON.GET", sessionKey(w.session, w.launched), ".players").Text()
	if err != nil {
		return nil, err
	}
	var docPlayers []struct {
		ID          any `json:"id"`
		CharacterID any `json:"character_id"`
		User        *struct {
			ID       any `json:"id"`
			FullName any `json:"full_name"`
			ImgURL   any `json:"img_url"`
		} `json:"user"`
	}
	if err := decodeNumbers([]byte(text), &docPlayers); err != nil {
		return nil, err
	}
	players := make([]any, 0, len(docPlayers))
	links := map[string]any{}
	for _, dp := range docPlayers {
		id := uidOf(dp.ID)
		if id == nil || dp.User == nil || uidOf(dp.User.ID) == nil {
			return nil, errors.New("игрок стола без id") // _Player у Python не соберётся
		}
		user := uidOf(dp.User.ID)
		players = append(players, map[string]any{"id": id.String(),
			"user": map[string]any{"id": user.String(), "full_name": dp.User.FullName, "img_url": dp.User.ImgURL}})
		if c := uidOf(dp.CharacterID); c != nil {
			links[c.String()] = user.String()
		}
	}
	var wf any
	if workflow != nil {
		wf = workflow
	}
	return map[string]any{
		"scene": sceneCtx, "players": players, "links": map[string]any{"characterToUserId": links},
		"actionKey": key, "actorUserId": actor.String(), "participants": participants, "workflow": wf, "input": input,
	}, nil
}

// turnWorkflow — Workflow.model_dump: поля по порядку модели, пропущенные — умолчаниями.
type turnWorkflow struct {
	raw    json.RawMessage
	status string
	tags   json.RawMessage
}

func parseTurnWorkflow(raw json.RawMessage) (turnWorkflow, error) {
	text := string(raw)
	o := parseOrdered(&text)
	if o == nil {
		return turnWorkflow{}, errors.New("правила вернули ход без состояния")
	}
	val := func(key, def string) json.RawMessage {
		if v := o.get(key); v != nil && !isNull(v) {
			return v
		}
		return json.RawMessage(def)
	}
	var key, stage string
	if json.Unmarshal(o.get("actionKey"), &key) != nil || json.Unmarshal(o.get("stageKey"), &stage) != nil {
		return turnWorkflow{}, errors.New("ход без actionKey или stageKey")
	}
	status := "active"
	if v := o.get("status"); v != nil {
		if json.Unmarshal(v, &status) != nil || status != "active" && status != "completed" && status != "canceled" {
			return turnWorkflow{}, errors.New("неизвестное состояние хода")
		}
	}
	statusRaw, _ := json.Marshal(status)
	tags := val("tags", "[]")
	shaped := ordered{{"actionKey", o.get("actionKey")}, {"stageKey", o.get("stageKey")},
		{"stageData", val("stageData", "{}")}, {"context", val("context", "{}")}, {"status", statusRaw}, {"tags", tags}}
	out, err := json.Marshal(shaped)
	return turnWorkflow{raw: out, status: status, tags: tags}, err
}

// uuidList — list[UUID] у pydantic: строки id в каноническом виде.
func uuidList(list []any) (json.RawMessage, error) {
	out := make([]string, 0, len(list))
	for _, v := range list {
		id, ok := pyUUID(v)
		if !ok {
			return nil, errors.New("не id участника")
		}
		out = append(out, id.String())
	}
	return json.Marshal(out)
}

// startTurn — run_scene_action: правила начинают ход, ядро кладёт его в список ходов.
func (s *Server) startTurn(ctx context.Context, w *liveWorld, user, sceneID uuid.UUID, key string) (bool, error) {
	if w.master == uuid.Nil {
		return false, nil
	}
	scenes, err := s.sceneRows(ctx, s.DB, w.session)
	if err != nil {
		return false, err
	}
	var scene *sceneInner
	for _, sc := range scenes {
		if sc.ID == sceneID {
			scene = sc
			break
		}
	}
	if scene == nil {
		return false, nil
	}
	participants, _ := json.Marshal(ordered{{"gmUserId", json.RawMessage(jsonText(w.master.String()))},
		{"initiatorUserId", json.RawMessage(jsonText(user.String()))}, {"participants", json.RawMessage("[]")},
		{"placeholders", json.RawMessage("{}")}})
	payload, err := s.turnPayload(ctx, w, scene, key, user, participants, nil, nil)
	if err != nil {
		return false, err
	}
	raw, err := s.Rules.Turn(ctx, s.Media, w.rule, "start", payload)
	if err != nil {
		s.Log.Warn("правила: ход не начат", "action", key, "err", err)
		return false, nil
	}
	var answer turnAnswer
	if err := decodeNumbers(raw, &answer); err != nil {
		return false, err
	}
	if err := answer.check(); err != nil {
		return false, err
	}
	if !answer.OK {
		s.Log.Error("workflow.start failed", "action_key", key, "scene_id", sceneID, "issues", string(answer.Issues))
		return false, nil
	}
	wf, err := parseTurnWorkflow(answer.Workflow)
	if err != nil {
		return false, err
	}
	seen, err := uuidList(answer.ParticipantIDs)
	if err != nil {
		return false, err
	}
	keyRaw, _ := json.Marshal(key)
	statusRaw, _ := json.Marshal(wf.status)
	canClose, _ := json.Marshal(answer.CanClose)
	record := ordered{
		{"id", json.RawMessage(jsonText(uuid.NewString()))}, {"actionKey", keyRaw}, {"can_close", canClose}, {"status", statusRaw},
		{"tags", wf.tags}, {"scene_id", json.RawMessage(jsonText(sceneID.String()))}, {"participants", participants},
		{"participantIds", seen}, {"workflow", wf.raw}, {"issues", json.RawMessage("[]")},
		{"lastError", json.RawMessage("null")}, {"sessionPatch", json.RawMessage("null")},
	}
	return inTx(ctx, s, func(tx pgx.Tx) (bool, error) {
		return true, s.saveActions(ctx, tx, w.session, func(all []ordered) ([]ordered, bool) {
			return append(all, record), true
		})
	})
}
