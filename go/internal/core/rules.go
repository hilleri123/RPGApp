package core

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"time"
)

// Сервис правил (go/cmd/rules), как его зовёт app/rules/client.py: карточки, кнопки, итоги.

// Systems — правила, которые знает ядро. id хранятся в сценариях, менять их нельзя.
var Systems = map[string]string{
	"dungeon_world":      "Dungeon World",
	"gumshoe":            "GUMSHOE",
	"gumshoe_with_tasks": "GUMSHOE_WITH_TASKS",
	"ezoterrorists":      "Ezoterrorists",
	"trail_of_cthulhu":   "Trail of Cthulhu",
	"blades_in_the_dark": "Blades in the Dark",
	"everyone_is_john":   "Everyone is John",
}

const (
	turnTimeout = 2 * time.Second
	// После сбоя необязательные вопросы (кнопки сцен) столько не задаём.
	restAfterFailure = 5 * time.Second
)

var rulesDown = failure{status: http.StatusServiceUnavailable, detail: "Правила сейчас не отвечают, попробуйте ещё раз"}

// Rules — клиент сервиса правил.
type Rules struct {
	URL  string
	HTTP *http.Client
	Log  *slog.Logger

	mu        sync.Mutex
	last      map[string]json.RawMessage
	restUntil time.Time
}

// Ask — вопрос без бросков. Не ответил за 2 секунды или ответил ошибкой — 503, ничего не записано.
func (rl *Rules) Ask(ctx context.Context, path string, body any, out any) error {
	raw, err := rl.post(ctx, path, body)
	rl.mu.Lock()
	if err != nil {
		rl.restUntil = time.Now().Add(restAfterFailure)
	} else {
		rl.restUntil = time.Time{}
	}
	rl.mu.Unlock()
	if err != nil {
		if rl.Log != nil {
			rl.Log.Warn("правила не ответили", "path", path, "err", err)
		}
		return rulesDown
	}
	return decodeNumbers(raw, out)
}

// Glance — вопрос, без ответа на который стол обойдётся: недавно молчавшие правила не ждём.
func (rl *Rules) Glance(ctx context.Context, path string, body any, out any) error {
	if rl == nil {
		return rulesDown
	}
	rl.mu.Lock()
	resting := time.Now().Before(rl.restUntil)
	rl.mu.Unlock()
	if resting {
		return rulesDown
	}
	return rl.Ask(ctx, path, body, out)
}

// decodeNumbers — JSON с числами как есть: 1.0 остаётся 1.0, как у Python, и версия карточки сходится.
func decodeNumbers(raw []byte, out any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	return dec.Decode(out)
}

// Remembered — то, что меняется только вместе с сервисом (схемы карточек): пока он молчит, годится прошлый ответ.
func (rl *Rules) Remembered(ctx context.Context, path string, body any, out any) error {
	keyRaw, _ := json.Marshal(body)
	key := path + " " + string(keyRaw)
	rl.mu.Lock()
	prev, known := rl.last[key]
	resting := time.Now().Before(rl.restUntil)
	rl.mu.Unlock()
	if known && resting {
		return decodeNumbers(prev, out)
	}
	var fresh json.RawMessage
	if err := rl.Ask(ctx, path, body, &fresh); err != nil {
		if known {
			return decodeNumbers(prev, out)
		}
		return err
	}
	rl.mu.Lock()
	if rl.last == nil {
		rl.last = map[string]json.RawMessage{}
	}
	rl.last[key] = fresh
	rl.mu.Unlock()
	return decodeNumbers(fresh, out)
}

func (rl *Rules) post(ctx context.Context, path string, body any) (json.RawMessage, error) {
	ctx, cancel := context.WithTimeout(ctx, turnTimeout)
	defer cancel()
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, rl.URL+path, bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	client := rl.HTTP
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	answer, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		if len(answer) > 300 {
			answer = answer[:300]
		}
		return nil, fmt.Errorf("%d: %s", resp.StatusCode, answer)
	}
	if !json.Valid(answer) {
		return nil, fmt.Errorf("ответ не JSON")
	}
	return answer, nil
}

// CardCheck — ответ правил на проверку карточки (ValidationResult у Python).
type CardCheck struct {
	OK     bool              `json:"ok"`
	Issues []json.RawMessage `json:"issues"`
	Result *EntityPayload    `json:"result"`
}

// EntityPayload — поля правил и теги объекта.
type EntityPayload struct {
	Data map[string]any `json:"data"`
	Tags []string       `json:"tags"`
}

// CheckCard проверяет карточку правилами системы (validate_entity_data у Python).
// Провалившаяся проверка не заменяет карточку пустой: при сохранении «всё равно» остаётся присланное.
func (rl *Rules) CheckCard(ctx context.Context, system, entity string, sent EntityPayload) (CardCheck, error) {
	if sent.Data == nil {
		sent.Data = map[string]any{}
	}
	if sent.Tags == nil {
		sent.Tags = []string{}
	}
	var res CardCheck
	err := rl.Ask(ctx, "/card", map[string]any{
		"system": system, "kind": "validate", "entity": entity, "data": sent.Data, "tags": sent.Tags,
	}, &res)
	if err != nil {
		return res, err
	}
	if res.Issues == nil {
		res.Issues = []json.RawMessage{}
	}
	if res.Result == nil {
		res.Result = &sent
	}
	if res.Result.Data == nil {
		res.Result.Data = map[string]any{}
	}
	if res.Result.Tags == nil {
		res.Result.Tags = []string{}
	}
	if entity == "location" {
		res.Result.Data = unwrapped(res.Result.Data)
	}
	// rule_id_str рядом с данными: по нему копия знает свои правила.
	res.Result.Data["rule_id_str"] = system
	return res, nil
}

// unwrapped — поля правил локации без обёртки {"data": …, "tags": …}, которую ставит Dungeon World.
func unwrapped(data map[string]any) map[string]any {
	for {
		inner, ok := data["data"].(map[string]any)
		if !ok {
			return data
		}
		for k := range data {
			if k != "data" && k != "tags" && k != "rule_id_str" {
				return data
			}
		}
		next := map[string]any{}
		for k, v := range inner {
			next[k] = v
		}
		if rule, ok := data["rule_id_str"]; ok {
			next["rule_id_str"] = rule
		}
		data = next
	}
}

var noRules = failure{status: http.StatusBadRequest, detail: "У сценария не выбраны правила"}

// checkedRule — правила сценария, которые знает ядро.
func checkedRule(rule *string) (string, error) {
	if rule == nil || *rule == "" {
		return "", noRules
	}
	if _, ok := Systems[*rule]; !ok {
		return "", failure{status: http.StatusNotFound, detail: "Правила не найдены: " + *rule}
	}
	return *rule, nil
}
