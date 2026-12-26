package core

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Шаг начатого хода: submit_action_step и patch_action_step (action_manager.py).
//
// Правила чистые: тот же шаг с тем же входом они решают так же. Поэтому, если ответ требует того,
// чего Go пока не умеет (операции над игрой, заготовленные рисунки, необычная строка журнала),
// Go ничего не пишет и отдаёт сообщение Python как есть, а тот спрашивает правила снова.

// errHandOff — Go за действие не берётся (то, что Python разбирал с исключением или иначе): ничего
// не записано, клиенту — отказ.
var errHandOff = errors.New("действие Go без сомнений не разбирает")

func parseTurnStep(b *Body, role, kind string) (wsAction, bool) {
	id, okID := reqUUID(b, "action_id")
	if !okID || b.Err() != nil {
		return wsAction{}, false
	}
	input := map[string]any{}
	rawInput := []byte("{}")
	if b.Has("input") {
		raw := bytes.TrimSpace(b.Raw("input"))
		if len(raw) == 0 || raw[0] != '{' || decodeNumbers(raw, &input) != nil {
			return wsAction{}, false
		}
		rawInput = raw
	}
	act := wsAction{role: role, kind: kind, fields: []string{"actions"}, runtime: true, logs: true}
	extra := &[]string{}
	act.extra = extra
	if kind == "submit_action_step" {
		act.scenes = true
	}
	act.run = func(ctx context.Context, s *Server, w *liveWorld, u User) (bool, error) {
		return s.stepTurn(ctx, w, u.ID, id, kind == "submit_action_step", rawInput, input, extra)
	}
	return act, true
}

// turnStep — то, что ядро держит про ход между шагами.
type turnStep struct {
	list     []ordered
	at       int
	record   ordered
	workflow turnWorkflow
	seenBy   json.RawMessage
}

func (s *Server) loadTurn(ctx context.Context, w *liveWorld, id uuid.UUID) (*turnStep, error) {
	var list []ordered
	_, err := inTx(ctx, s, func(tx pgx.Tx) (bool, error) {
		var err error
		list, err = loadRows(ctx, tx, "session_action", w.session)
		return true, err
	})
	if err != nil {
		return nil, err
	}
	for i, a := range list {
		list[i] = actionRecord(a)
		if rid, ok := a.rowID("id"); ok && rid == id {
			st := &turnStep{list: list, at: i, record: list[i]}
			// ActionContext.workflow — модель Workflow: без actionKey и stageKey Python падает.
			wf := st.record.get("workflow")
			if st.workflow, err = parseTurnWorkflow(wf); err != nil {
				return nil, err
			}
			st.seenBy = st.record.get("participantIds")
			for j := i + 1; j < len(list); j++ {
				list[j] = actionRecord(list[j])
			}
			return st, nil
		}
	}
	return nil, nil
}

// askTurn — _ask_rules и _rules_turn: шаг у правил, а если они молчат — отказ с причиной.
func (s *Server) askTurn(ctx context.Context, w *liveWorld, st *turnStep, user uuid.UUID, kind string,
	input map[string]any) (turnAnswer, json.RawMessage, error) {
	var sceneID uuid.UUID
	if id, ok := st.record.rowID("scene_id"); ok {
		sceneID = id
	}
	scenes, err := s.sceneRows(ctx, s.DB, w.session)
	if err != nil {
		return turnAnswer{}, nil, err
	}
	var scene *sceneInner
	for _, sc := range scenes {
		if sc.ID == sceneID {
			scene = sc
		}
	}
	if scene == nil {
		return turnAnswer{}, nil, errors.New("сцены хода нет") // _build_scene_payload: RuntimeError
	}
	var key string
	_ = json.Unmarshal(st.record.get("actionKey"), &key)
	payload, err := s.turnPayload(ctx, w, scene, key, user, st.record.get("participants"), st.workflow.raw, input)
	if err != nil {
		return turnAnswer{}, nil, err
	}
	raw, err := s.Rules.Turn(ctx, s.Media, w.rule, kind, payload)
	if err != nil {
		s.Log.Warn("правила не ответили на шаг хода", "action", key, "kind", kind, "err", err)
		issues, _ := json.Marshal([]ordered{{{"path", json.RawMessage(`""`)}, {"level", json.RawMessage(`"error"`)},
			{"message", json.RawMessage(jsonText(rulesDown.detail))}}})
		raw, _ = json.Marshal(ordered{{"ok", json.RawMessage("false")}, {"issues", issues},
			{"workflow", st.workflow.raw}, {"participantIds", st.seenBy}})
	}
	var answer turnAnswer
	if err := decodeNumbers(raw, &answer); err != nil {
		return turnAnswer{}, nil, err
	}
	if err := answer.check(); err != nil {
		return turnAnswer{}, nil, err
	}
	if len(bytes.TrimSpace(answer.Issues)) == 0 {
		answer.Issues = json.RawMessage("[]")
	}
	return answer, raw, nil
}

// stepTurn — submit_action_step (submit) и patch_action_step.
func (s *Server) stepTurn(ctx context.Context, w *liveWorld, user, id uuid.UUID, submit bool, rawInput []byte,
	input map[string]any, extra *[]string) (done bool, err error) {
	st, err := s.loadTurn(ctx, w, id)
	if err != nil || st == nil {
		return false, err
	}
	// Вход копируется: если шаг уйдёт Python, сообщение должно остаться прежним.
	input = cloneInput(input)
	claimed, ok, err := s.takeSeeds(ctx, w, user, st.workflow.raw, rawInput, input)
	if !ok {
		return false, errHandOff
	}
	// Жесты остаются забранными, только если шаг принят; иначе — назад в начало запаса,
	// в том числе когда шаг уходит Python: он заберёт их снова.
	kept := false
	defer func() {
		if (!kept || errors.Is(err, errHandOff)) && len(claimed) > 0 {
			s.giveBackSeeds(ctx, w, user, claimed)
		}
	}()
	if err != nil {
		return false, err
	}
	kind := "patch"
	if submit {
		kind = "submit"
	}
	answer, _, err := s.askTurn(ctx, w, st, user, kind, input)
	if err != nil {
		return false, err
	}
	// Черновик шага держит жесты, если правила его приняли.
	kept = !submit && answer.OK
	seen, err := uuidList(answer.ParticipantIDs)
	if err != nil {
		return false, err
	}
	var key string
	_ = json.Unmarshal(st.record.get("actionKey"), &key)
	logs, ok := turnLogs(answer.LogEvents, id, key, user)
	if !ok {
		return false, errHandOff
	}
	record := st.record.with("participantIds", seen)
	if !submit {
		return s.patchTurn(ctx, w, st, record, answer, logs, user, extra)
	}
	ops, okOps := planOps(answer.Operations)
	if !okOps {
		return false, errHandOff // то, что Python разобрал бы с исключением
	}
	if !answer.OK {
		record = record.with("issues", answer.Issues).with("lastError", turnError("submit", answer.Issues))
		return true, s.saveTurns(ctx, w, st, record)
	}
	wf, err := parseTurnWorkflow(answer.Workflow)
	if err != nil {
		return false, err
	}
	var prevStatus string
	_ = json.Unmarshal(st.record.get("status"), &prevStatus)
	status, _ := json.Marshal(wf.status)
	canClose, _ := json.Marshal(answer.CanClose)
	record = record.with("issues", answer.Issues).with("workflow", wf.raw).with("tags", wf.tags).
		with("status", status).with("can_close", canClose)
	if len(ops) > 0 {
		// Ход уже изменил игру: отменить его нельзя.
		record = record.with("sessionPatch", json.RawMessage(fmt.Sprintf(`{"operations":%d}`, len(ops))))
	}
	if wf.status == "completed" && prevStatus != "completed" {
		lines, ok := workflowLogLines(wf.raw)
		if !ok {
			return false, errHandOff
		}
		for _, line := range lines {
			logs = append(logs, turnLog{action: id, key: key, text: &line, actionID: &id, actionKey: &key,
				tags: []string{"workflow"}})
		}
	}
	sceneID, _ := record.rowID("scene_id")
	refused, gone, err := s.commitTurn(ctx, w, user, sceneID, record, ops)
	if err != nil {
		return false, err
	}
	if refused != "" {
		// Операцию нельзя выполнить или ход убрали, пока правила думали: ход остаётся прежним.
		issues, _ := json.Marshal([]ordered{{{"path", json.RawMessage(`""`)}, {"level", json.RawMessage(`"error"`)},
			{"message", json.RawMessage(jsonText(refused))}}})
		before := st.record.with("issues", issues).with("lastError", turnError("submit", issues))
		return true, s.saveTurns(ctx, w, st, before)
	}
	kept = true
	*extra = append(*extra, "scenes")
	for _, item := range gone {
		if err := s.forgetObject(ctx, w, item, &[]string{}); err != nil {
			return false, err
		}
	}
	if len(ops) > 0 {
		*extra = append(*extra, "characters", "npcs", "items")
	}
	if len(logs) > 0 {
		if err := s.writeTurnLogs(ctx, w, user, logs); err != nil {
			// Ход уже записан: ошибка журнала заставила бы клиента прислать шаг ещё раз.
			s.Log.Error("журнал хода", "action", id, "err", err)
		} else {
			*extra = append(*extra, "logs")
		}
	}
	_, err = s.runScenes(ctx, w, func(ctx context.Context, sw *sceneWork) (bool, error) {
		sc := sw.find(sceneID)
		if sc == nil {
			return false, nil
		}
		return true, sw.recompute(ctx, sc)
	}, &[]string{})
	return true, err
}

// patchTurn — черновик шага: стадия остаётся той же, операции правил не применяются.
func (s *Server) patchTurn(ctx context.Context, w *liveWorld, st *turnStep, record ordered, answer turnAnswer,
	logs []turnLog, user uuid.UUID, extra *[]string) (bool, error) {
	record = record.with("issues", answer.Issues)
	if answer.OK {
		wf, err := parseTurnWorkflow(answer.Workflow)
		if err != nil {
			return false, err
		}
		var stage string
		_ = json.Unmarshal(st.workflow.raw, &struct {
			StageKey *string `json:"stageKey"`
		}{&stage})
		shaped := parseOrderedRaw(wf.raw)
		if stage != "" {
			shaped = shaped.with("stageKey", json.RawMessage(jsonText(stage)))
		}
		body, err := json.Marshal(shaped)
		if err != nil {
			return false, err
		}
		record = record.with("workflow", body)
		if !bytes.Equal(bytes.TrimSpace(wf.tags), []byte("[]")) {
			record = record.with("tags", wf.tags)
		}
	} else {
		record = record.with("lastError", turnError("patch", answer.Issues))
	}
	if err := s.saveTurns(ctx, w, st, record); err != nil {
		return false, err
	}
	if !answer.OK || len(answer.LogEvents) == 0 {
		return true, nil
	}
	if err := s.writeTurnLogs(ctx, w, user, logs); err != nil {
		s.Log.Error("журнал хода", "err", err)
	}
	*extra = append(*extra, "logs")
	return true, nil
}

func parseOrderedRaw(raw json.RawMessage) ordered {
	text := string(raw)
	if o := parseOrdered(&text); o != nil {
		return o
	}
	return ordered{}
}

func turnError(at string, issues json.RawMessage) json.RawMessage {
	out, _ := json.Marshal(ordered{{"at", json.RawMessage(jsonText(at))}, {"issues", issues}})
	return out
}

// saveTurns — _save_actions: весь список ходов с этим ходом на его месте.
func (s *Server) saveTurns(ctx context.Context, w *liveWorld, st *turnStep, record ordered) error {
	_, err := inTx(ctx, s, func(tx pgx.Tx) (bool, error) {
		return true, s.saveActions(ctx, tx, w.session, func(all []ordered) ([]ordered, bool) {
			for i, a := range all {
				if rid, ok := a.rowID("id"); ok {
					if want, _ := record.rowID("id"); rid == want {
						all[i] = record
						return all, true
					}
				}
			}
			_ = st
			return all, false
		})
	})
	return err
}

// commitTurn — _commit_turn: рисунки бросков — в жесты, операции правил и ход — одной транзакцией.
// Непустой ответ — текст отказа: операцию нельзя выполнить или строки хода уже нет.
func (s *Server) commitTurn(ctx context.Context, w *liveWorld, user, scene uuid.UUID, record ordered,
	ops []turnOp) (string, []uuid.UUID, error) {
	body, err := json.Marshal(record)
	if err != nil {
		return "", nil, err
	}
	id, _ := record.rowID("id")
	stamp, err := s.turnStamp(ctx, w, scene)
	if err != nil {
		return "", nil, err
	}
	refused := ""
	var gone []uuid.UUID
	_, err = inTx(ctx, s, func(tx pgx.Tx) (string, error) {
		gone = nil
		g := gestureMaker{s: s, tx: tx, ctx: ctx, session: w.session}
		body, err := g.apply(body)
		if err != nil {
			return "", err
		}
		done := &turnOps{s: s, w: w, tx: tx, user: user, stamp: stamp}
		err = done.apply(ctx, ops)
		gone = done.gone
		if err != nil {
			var no opRefusal
			if errors.As(err, &no) {
				refused = no.msg
				return "", errRollback
			}
			return "", err
		}
		var pos json.RawMessage
		err = tx.QueryRow(ctx, `SELECT coalesce((body::jsonb)->'_position', '0')::text FROM session_action
			WHERE id = $1 FOR UPDATE`, id).Scan(&pos)
		if errors.Is(err, pgx.ErrNoRows) {
			refused = "Ход уже убран"
			return "", errRollback
		}
		if err != nil {
			return "", err
		}
		text, err := parseOrderedRaw(body).with("_position", pos).MarshalJSON()
		if err != nil {
			return "", err
		}
		_, err = tx.Exec(ctx, `UPDATE session_action SET body = $1::text::json WHERE id = $2`, string(text), id)
		return "", err
	})
	if errors.Is(err, errRollback) {
		// Python записал жесты своей транзакцией ещё до операций: они остаются и после отказа.
		_, gerr := inTx(ctx, s, func(tx pgx.Tx) (bool, error) {
			_, err := gestureMaker{s: s, tx: tx, ctx: ctx, session: w.session}.apply(body)
			return true, err
		})
		return refused, nil, gerr
	}
	return "", gone, err
}

// errRollback — транзакция откатывается, но это не сбой: ответ уже готов.
var errRollback = errors.New("откат")

// seedKeys — SEED_KEYS: поля с рисунком броска.
var seedKeys = map[string]bool{"roll_seed": true, "damage_seed": true, "seed": true, "canvas_seed": true, "canvasSeed": true}

// gestureMaker — materialize_gestures: рисунок уходит в файл и строку roll_gesture, в ходе
// остаются хэш, id жеста и адрес картинки.
type gestureMaker struct {
	s       *Server
	tx      pgx.Tx
	ctx     context.Context
	session uuid.UUID
}

func (g gestureMaker) apply(raw json.RawMessage) (json.RawMessage, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return raw, nil
	}
	switch trimmed[0] {
	case '[':
		var items []json.RawMessage
		if err := json.Unmarshal(trimmed, &items); err != nil {
			return nil, err
		}
		changed := false
		for i, item := range items {
			out, err := g.apply(item)
			if err != nil {
				return nil, err
			}
			if !bytes.Equal(out, item) {
				items[i], changed = out, true
			}
		}
		if !changed {
			return raw, nil
		}
		return json.Marshal(items)
	case '{':
		node := parseOrderedRaw(trimmed)
		out := ordered{}
		changed := false
		for _, kv := range node {
			var seed string
			if seedKeys[kv.key] && json.Unmarshal(kv.val, &seed) == nil && strings.HasPrefix(seed, "data:image") {
				ref, err := g.gesture(seed)
				if err != nil {
					return nil, err
				}
				out = out.with(kv.key, json.RawMessage(jsonText(ref.hash))).
					with(kv.key+"_gesture_id", json.RawMessage(jsonText(ref.id))).
					with(kv.key+"_gesture_url", json.RawMessage(jsonText(ref.url)))
				if kv.key != "damage_seed" {
					out = out.with("gesture_id", json.RawMessage(jsonText(ref.id))).
						with("gesture_url", json.RawMessage(jsonText(ref.url)))
				}
				changed = true
				continue
			}
			value, err := g.apply(kv.val)
			if err != nil {
				return nil, err
			}
			if !bytes.Equal(value, kv.val) {
				changed = true
			}
			out = out.with(kv.key, value)
		}
		if !changed {
			return raw, nil
		}
		return json.Marshal(out)
	}
	return raw, nil
}

type gestureRef struct{ id, url, hash string }

func (g gestureMaker) gesture(seed string) (gestureRef, error) {
	hash, image, err := g.s.Media.storeSeedImage(seed)
	if err != nil {
		return gestureRef{}, err
	}
	id := uuid.New()
	now := time.Now().UTC()
	if _, err := g.tx.Exec(g.ctx, `INSERT INTO roll_gesture (id, session_id, user_id, created_at, seed_hash, image_ref,
		reason, version, changed_at) VALUES ($1, $2, NULL, $3, $4, $5, NULL, 1, $3)`,
		id, g.session, now, nilIfEmpty(hash), image); err != nil {
		return gestureRef{}, err
	}
	return gestureRef{id: id.String(), url: g.s.Media.seedImageURL(image), hash: hash}, nil
}

func nilIfEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// seedImageURL — seed_image_url: BASE_URL + MEDIA_URL_PREFIX + путь; без файла — пусто.
func (m *Media) seedImageURL(ref *string) string {
	if ref == nil || *ref == "" {
		return ""
	}
	return m.BaseURL + m.URLPrefix + "/" + strings.TrimLeft(*ref, "/")
}

// workflowLogLines — extract_workflow_log_lines. false — строка не текст: str() у Python Go не повторит.
func workflowLogLines(raw json.RawMessage) ([]string, bool) {
	var wf struct {
		Context json.RawMessage `json:"context"`
	}
	if json.Unmarshal(raw, &wf) != nil {
		return nil, false
	}
	var ctxBody struct {
		Entry json.RawMessage `json:"entry"`
	}
	if len(wf.Context) == 0 || isNull(wf.Context) || json.Unmarshal(wf.Context, &ctxBody) != nil {
		return nil, true
	}
	var entry struct {
		Lines json.RawMessage `json:"log_lines"`
	}
	if len(ctxBody.Entry) == 0 || isNull(ctxBody.Entry) || json.Unmarshal(ctxBody.Entry, &entry) != nil {
		return nil, true
	}
	var lines []any
	if len(entry.Lines) == 0 || decodeNumbers(entry.Lines, &lines) != nil {
		return nil, true
	}
	out := []string{}
	for _, l := range lines {
		// str(x): число, True и None тоже становятся строкой; repr списка и словаря Go не повторяет.
		var text string
		switch x := l.(type) {
		case string:
			text = x
		case nil:
			text = "None"
		case bool:
			text = "False"
			if x {
				text = "True"
			}
		case json.Number:
			var ok bool
			if text, ok = pyNumStr(x); !ok {
				return nil, false
			}
		default:
			return nil, false
		}
		if pyStrip(text) != "" {
			out = append(out, text)
		}
	}
	return out, true
}

// turnLog — строка журнала хода: LogActionText (text) или LogRoll (roll).
type turnLog struct {
	action    uuid.UUID // ход, к которому строка: запись броска берёт его, если у строки своего нет
	key       string
	text      *string
	actionID  *uuid.UUID
	actionKey *string
	tags      []string
	roll      *turnRoll
	id        *uuid.UUID // свой id строки от правил; без него — новый
}

type turnRoll struct {
	title, rollKind string
	dice            []int
	total           *int
	outcome, seed   *string
	gestureID       *uuid.UUID
	meta            json.RawMessage
}

// turnLogs — log_event_draft_to_model для каждой заготовки строки. false — заготовку Go
// без сомнений не разберёт: пусть строит Python.
func turnLogs(drafts []json.RawMessage, action uuid.UUID, key string, user uuid.UUID) ([]turnLog, bool) {
	out := []turnLog{}
	for _, raw := range drafts {
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) == 0 || trimmed[0] != '{' {
			return nil, false // не бывает: check уже отказал
		}
		d := parseOrderedRaw(trimmed)
		var logType any
		_ = decodeNumbers(d.get("log_type"), &logType)
		if logType != "action_text" && logType != "roll" {
			continue // неизвестный вид — Python только пишет предупреждение
		}
		// Время строки pydantic читает по своим правилам: такую заготовку строит Python.
		if d.get("dt") != nil {
			return nil, false
		}
		l := turnLog{action: action, key: key, actionID: &action, actionKey: &key}
		if v := d.get("id"); v != nil {
			id, ok := pyUUIDText(v)
			if !ok {
				return nil, false // null и прочее pydantic не примет: падает Python
			}
			l.id = &id
		}
		if v := d.get("action_id"); v != nil {
			if isNull(v) {
				l.actionID = nil
			} else if id, ok := pyUUIDText(v); ok {
				l.actionID = &id
			} else {
				return nil, false
			}
		}
		if v := d.get("action_key"); v != nil {
			if isNull(v) {
				l.actionKey = nil
			} else if s, ok := strictString(v); ok {
				l.actionKey = &s
			} else {
				return nil, false
			}
		}
		if logType == "action_text" {
			text, ok := strictString(d.get("text"))
			if !ok {
				return nil, false
			}
			l.text = &text
			l.tags = []string{}
			if v := d.get("tags"); v != nil {
				if json.Unmarshal(v, &l.tags) != nil || l.tags == nil {
					return nil, false
				}
			}
			out = append(out, l)
			continue
		}
		r := &turnRoll{rollKind: "dice.roll", dice: []int{}, meta: json.RawMessage("{}")}
		if v := d.get("title"); v != nil {
			s, ok := strictString(v)
			if !ok {
				return nil, false
			}
			r.title = s
		}
		if v := d.get("roll_kind"); v != nil {
			s, ok := strictString(v)
			if !ok {
				return nil, false
			}
			r.rollKind = s
		}
		if v := d.get("dice"); v != nil {
			var dice []json.Number
			if decodeNumbers(v, &dice) != nil || dice == nil {
				return nil, false
			}
			for _, n := range dice {
				i, ok := strictInt(n)
				if !ok {
					return nil, false
				}
				r.dice = append(r.dice, i)
			}
		}
		if v := d.get("total"); v != nil && !isNull(v) {
			var n json.Number
			if decodeNumbers(v, &n) != nil {
				return nil, false
			}
			i, ok := strictInt(n)
			if !ok {
				return nil, false
			}
			r.total = &i
		}
		for _, f := range []struct {
			key string
			to  **string
		}{{"outcome", &r.outcome}, {"seed", &r.seed}} {
			if v := d.get(f.key); v != nil && !isNull(v) {
				s, ok := strictString(v)
				if !ok {
					return nil, false
				}
				*f.to = &s
			}
		}
		if v := d.get("gesture_id"); v != nil && !isNull(v) {
			id, ok := pyUUIDText(v)
			if !ok {
				return nil, false
			}
			r.gestureID = &id
		}
		if v := d.get("meta"); v != nil {
			t := bytes.TrimSpace(v)
			if len(t) == 0 || t[0] != '{' {
				return nil, false
			}
			r.meta = t
		}
		l.roll = r
		out = append(out, l)
	}
	return out, true
}

func strictString(raw json.RawMessage) (string, bool) {
	var s string
	t := bytes.TrimSpace(raw)
	if len(t) == 0 || t[0] != '"' || json.Unmarshal(t, &s) != nil {
		return "", false
	}
	return s, true
}

// strictInt — целое без дробной части, как int у pydantic для числа из JSON.
func strictInt(n json.Number) (int, bool) {
	i, err := n.Int64()
	return int(i), err == nil
}

// writeTurnLogs — _log_step: строки по порядку; бросок — ещё жест и запись в историю бросков.
func (s *Server) writeTurnLogs(ctx context.Context, w *liveWorld, user uuid.UUID, logs []turnLog) error {
	lines := make([]ordered, 0, len(logs))
	for _, l := range logs {
		raw := func(v any) json.RawMessage { out, _ := json.Marshal(v); return out }
		id := uuid.New()
		if l.id != nil {
			id = *l.id
		}
		body := ordered{}.with("id", raw(id)).with("dt", raw(pyTime(time.Now()))).with("user_id", raw(user))
		if l.roll == nil {
			body = body.with("log_type", raw("action_text")).with("text", raw(*l.text)).
				with("action_id", raw(l.actionID)).with("action_key", raw(l.actionKey)).with("tags", raw(l.tags))
			lines = append(lines, body)
			continue
		}
		r := l.roll
		if err := s.persistRoll(ctx, w, user, l, r); err != nil {
			return err
		}
		body = body.with("log_type", raw("roll")).with("action_id", raw(l.actionID)).with("action_key", raw(l.actionKey)).
			with("title", raw(r.title)).with("roll_kind", raw(r.rollKind)).with("dice", raw(r.dice)).
			with("total", raw(r.total)).with("outcome", raw(r.outcome)).with("seed", raw(sanitizeLogSeed(r.seed))).
			with("gesture_id", raw(r.gestureID)).with("meta", r.meta)
		lines = append(lines, body)
	}
	return s.insertLogLines(ctx, w, lines)
}

// persistRoll — create_gesture_from_seed и persist_roll_record для строки броска.
func (s *Server) persistRoll(ctx context.Context, w *liveWorld, user uuid.UUID, l turnLog, r *turnRoll) error {
	seed := ""
	if r.seed != nil {
		seed = *r.seed
	}
	if strings.HasPrefix(seed, "data:image") {
		hash, image, err := s.Media.storeSeedImage(seed)
		if err != nil {
			return err
		}
		id := uuid.New()
		now := time.Now().UTC()
		var reason *string
		if r.title != "" {
			reason = &r.title
		}
		if _, err := s.DB.Exec(ctx, `INSERT INTO roll_gesture (id, session_id, user_id, created_at, seed_hash, image_ref,
			reason, version, changed_at) VALUES ($1, $2, $3, $4, $5, $6, $7, 1, $4)`,
			id, w.session, user, now, nilIfEmpty(hash), image, reason); err != nil {
			return err
		}
		r.gestureID = &id
	}
	hash, image, err := s.Media.storeSeedImage(seed)
	if err != nil {
		return err
	}
	var meta map[string]any
	_ = decodeNumbers(r.meta, &meta)
	// Запись истории — не главное: Python при сбое лишь пишет ошибку в лог.
	optText := func(v any) (*string, bool) {
		if !truthy(v) {
			return nil, true
		}
		s, ok := v.(string)
		return &s, ok
	}
	var character *uuid.UUID
	if c := meta["character_id"]; truthy(c) {
		id, ok := pyUUID(c)
		if !ok {
			return nil
		}
		character = &id
	}
	system, okSystem := optText(meta["system_id"])
	expr := meta["expression"]
	if !truthy(expr) {
		expr = meta["stat_id"]
	}
	expression, okExpr := optText(expr)
	if !okSystem || !okExpr {
		return nil
	}
	// getattr(log, "action_id", None) or action.id — и то же для ключа.
	actionID := &l.action
	if l.actionID != nil {
		actionID = l.actionID
	}
	actionKey := &l.key
	if l.actionKey != nil && *l.actionKey != "" {
		actionKey = l.actionKey
	}
	if *actionKey == "" {
		actionKey = nil
	}
	rollKind := r.rollKind
	if rollKind == "" {
		rollKind = "dice.roll"
	}
	dice, _ := json.Marshal(r.dice)
	if _, err := s.DB.Exec(ctx, `INSERT INTO roll_record (id, session_id, user_id, player_id, character_id, action_id,
		action_key, roll_kind, system_id, title, expression, dice, total, outcome, seed_hash, seed_image_ref, meta, created_at)
		VALUES ($1, $2, $3, NULL, $4, $5, $6, $7, $8, $9, $10, $11::text::json, $12, $13, $14, $15, $16::text::json, $17)`,
		uuid.New(), w.session, user, character, actionID, actionKey, rollKind, system, r.title, expression, string(dice),
		r.total, r.outcome, nilIfEmpty(hash), image, string(r.meta), time.Now().UTC()); err != nil {
		s.Log.Error("persist_roll_record", "session", w.session, "err", err)
	}
	return nil
}

// sanitizeLogSeed — sanitize_log_seed: в журнале вместо рисунка его хэш.
func sanitizeLogSeed(seed *string) *string {
	if seed == nil || *seed == "" {
		return nil
	}
	if strings.HasPrefix(*seed, "data:image") || len([]rune(*seed)) > 256 {
		h := seedHash32(*seed)
		return &h
	}
	return seed
}

// seedHash32 — seed_hash_of: sha256 строки, первые 32 знака.
func seedHash32(seed string) string {
	sum := sha256.Sum256([]byte(seed))
	return hex.EncodeToString(sum[:])[:32]
}
