package rules_test

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"rpg/internal/rules"
)

const gm, player = "gm", "player"

func ask(t *testing.T, b *rules.Book, body any) (int, rules.Response) {
	t.Helper()
	raw, ok := body.(string)
	if !ok {
		encoded, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		raw = string(encoded)
	}
	w := httptest.NewRecorder()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	b.Handler(log).ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/turn", bytes.NewBufferString(raw)))
	var out rules.Response
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

func request(kind, key string, wf *rules.Workflow, input map[string]any) rules.Request {
	return rules.Request{
		System: "dungeon_world", Kind: kind, ActionKey: key, Actor: gm, Workflow: wf, Input: input,
		Participants: rules.Participants{GM: gm, Initiator: gm},
		Scene:        rules.Scene{ID: "scene", Characters: []rules.Object{{ID: "bran", Name: "Бран"}}},
	}
}

func TestRollIsAskedFromCore(t *testing.T) {
	const key = "common.free_dice_roll"
	_, start := ask(t, book(), request("start", key, nil, nil))
	_, declared := ask(t, book(), request("submit", key, start.Workflow, map[string]any{"expression": "2d6"}))

	throw := request("submit", key, declared.Workflow, map[string]any{"roll_seed": "рисунок"})
	_, asked := ask(t, book(), throw)
	if len(asked.Need) != 1 || asked.Need[0].Seed != "рисунок" || asked.Need[0].Expression != "2d6" {
		t.Fatalf("просьба о броске: %+v", asked.Need)
	}
	if asked.Workflow != nil || len(asked.Operations)+len(asked.LogEvents) > 0 {
		t.Fatal("до броска ход не должен меняться")
	}
	throw.Rolls = map[string]rules.Roll{"roll": {Dice: []int{2, 5}, Total: 7}}
	_, done := ask(t, book(), throw)
	if !done.OK || len(done.Need) > 0 || len(done.LogEvents) != 1 {
		t.Fatalf("после броска: %+v", done)
	}
}

func TestFreeRollTakesASumOfDice(t *testing.T) {
	const key = "common.free_dice_roll"
	_, start := ask(t, book(), request("start", key, nil, nil))
	_, empty := ask(t, book(), request("submit", key, start.Workflow, map[string]any{"expression": ""}))
	if empty.OK || len(empty.Issues) == 0 {
		t.Fatal("без кубов бросать нечего")
	}
	_, declared := ask(t, book(), request("submit", key, start.Workflow, map[string]any{"expression": "2d6 + d8"}))
	throw := request("submit", key, declared.Workflow, map[string]any{"roll_seed": "рисунок"})
	_, asked := ask(t, book(), throw)
	if len(asked.Need) != 1 || asked.Need[0].Expression != "2d6+1d8" {
		t.Fatalf("сумма кубов: %+v", asked.Need)
	}
	_, many := ask(t, book(), request("submit", key, start.Workflow, map[string]any{"expression": "60d6+50d8"}))
	if many.OK {
		t.Fatal("больше 100 кубов разом")
	}
}

func TestFinishedTurnIsNotRepeated(t *testing.T) {
	_, start := ask(t, book(), request("start", "grant_xp", nil, nil))
	give := map[string]any{"character_ids": []string{"bran", "bran"}, "amount": 1}
	_, done := ask(t, book(), request("submit", "grant_xp", start.Workflow, give))
	if !done.OK || len(done.Operations) != 2 { // опыт и строка летописи, хотя герой отмечен дважды
		t.Fatalf("%+v", done)
	}
	_, again := ask(t, book(), request("submit", "grant_xp", done.Workflow, give))
	if again.OK || len(again.Operations) > 0 {
		t.Fatal("двойное нажатие выдало опыт ещё раз")
	}
}

type broken struct{ rules.Action }

func (broken) Key() string             { return "broken" }
func (broken) Start(*rules.Turn) error { panic("ой") }

func TestBadRequests(t *testing.T) {
	b := rules.NewBook([]rules.Action{broken{}})
	for name, c := range map[string]struct {
		body any
		code int
	}{
		"не JSON":        {"{", http.StatusUnprocessableEntity},
		"чужой ход":      {request("start", "нет такого", nil, nil), http.StatusNotFound},
		"правила упали":  {request("start", "broken", nil, nil), http.StatusInternalServerError},
		"ход не начат":   {request("submit", "broken", nil, nil), http.StatusInternalServerError},
		"неизвестно что": {request("close", "broken", &rules.Workflow{Status: rules.Active}, nil), http.StatusInternalServerError},
	} {
		if code, _ := ask(t, b, c.body); code != c.code {
			t.Errorf("%s: %d вместо %d", name, code, c.code)
		}
	}
}

// Ядро ждёт списки, а не null.
func TestNoNulls(t *testing.T) {
	_, start := ask(t, book(), request("start", "grant_xp", nil, nil))
	raw, _ := json.Marshal(start)
	if bytes.Contains(raw, []byte("null")) {
		t.Fatalf("%s", raw)
	}
}
