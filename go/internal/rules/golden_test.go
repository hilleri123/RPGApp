package rules_test

import (
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"

	"rpg/internal/rules"
	"rpg/internal/rules/blades"
	"rpg/internal/rules/common"
	"rpg/internal/rules/dungeonworld"
	"rpg/internal/rules/gumshoe"
	"rpg/internal/rules/john"
)

func book() *rules.Book {
	return rules.NewBook([]rules.Action{common.FreeRoll{}}, append(gumshoe.Systems(), dungeonworld.System(), blades.System(), john.System())...)
}

// Ответы прежних правил на Python сняты до удаления их кода. Новые обязаны ответить так же.
//
// Намеренные отличия: английские отказы переведены, а бросок больше не попадает в журнал дважды
// (в прежнем ответе он лежал и в logEvents, и в broadcasts). Свободный бросок начинается
// без кубов (раньше подставлял 1d6) и принимает их сумму, поэтому и отказ о формате другой.
func TestSameAsBefore(t *testing.T) {
	raw, err := os.ReadFile("testdata/old_small.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Name     string          `json:"name"`
		Request  rules.Request   `json:"request"`
		Response json.RawMessage `json:"response"`
	}
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		t.Run(c.Name, func(t *testing.T) {
			got, err := book().Run(c.Request)
			if err != nil {
				t.Fatal(err)
			}
			var old struct {
				OK             bool             `json:"ok"`
				Issues         []rules.Issue    `json:"issues"`
				Workflow       map[string]any   `json:"workflow"`
				ParticipantIDs []string         `json:"participantIds"`
				LogEvents      []map[string]any `json:"logEvents"`
				CanClose       bool             `json:"can_close"`
				SessionPatch   struct {
					Characters []struct {
						ID        string         `json:"id"`
						DataPatch map[string]any `json:"dataPatch"`
					} `json:"characters"`
				} `json:"sessionPatch"`
				ChronicleLines []map[string]any `json:"chronicleLines"`
			}
			if err := json.Unmarshal(c.Response, &old); err != nil {
				t.Fatal(err)
			}
			if got.OK != old.OK || got.CanClose != old.CanClose {
				t.Fatalf("ok=%v can_close=%v, было %v и %v: %v", got.OK, got.CanClose, old.OK, old.CanClose, got.Issues)
			}
			if !old.OK {
				if len(got.Operations) > 0 || len(got.LogEvents) > 0 {
					t.Fatal("отклонённый шаг что-то меняет")
				}
				was := old.Issues[0].Message
				if c.Request.ActionKey == "common.free_dice_roll" && strings.Contains(was, "NdM") {
					if !strings.Contains(got.Issues[0].Message, "2d6+1d8") {
						t.Fatalf("отказ о формате должен показать сумму кубов: %q", got.Issues[0].Message)
					}
				} else if !strings.ContainsAny(was, "abcdefghijklmnopqrstuvwxyz") || strings.Contains(was, "NdM") {
					same(t, "отказ", got.Issues[0].Message, was)
				}
				return
			}
			if c.Request.ActionKey == "common.free_dice_roll" && c.Request.Kind == "start" {
				context := old.Workflow["context"].(map[string]any)
				if context["expression"] != "1d6" {
					t.Fatalf("прежде бросок начинался с 1d6: %v", context["expression"])
				}
				context["expression"] = "" // теперь без кубов
			}
			same(t, "ход", got.Workflow, old.Workflow)
			same(t, "кому виден", got.ParticipantIDs, old.ParticipantIDs)
			same(t, "журнал", got.LogEvents, old.LogEvents)

			xp, lines := map[string]int{}, []any{}
			for _, op := range got.Operations {
				switch op["op"] {
				case "data.add":
					id := op["id"].(string)
					xp[id] = (&rules.Turn{Request: c.Request}).Character(id).Int("xp") + op["by"].(int)
				case "chronicle.add":
					lines = append(lines, op["line"])
				}
			}
			if len(xp) != len(old.SessionPatch.Characters) {
				t.Fatalf("опыт получили %d, было %d", len(xp), len(old.SessionPatch.Characters))
			}
			for _, was := range old.SessionPatch.Characters {
				if xp[was.ID] != rules.Int(was.DataPatch["xp"]) {
					t.Errorf("опыт %s: %d, было %v", was.ID, xp[was.ID], was.DataPatch["xp"])
				}
			}
			for _, line := range old.ChronicleLines {
				delete(line, "render") // строки летописи ядро теперь всегда оформляет само
			}
			same(t, "летопись", lines, old.ChronicleLines)
		})
	}
}

func same(t *testing.T, what string, got, want any) {
	t.Helper()
	plain := func(v any) (out any) {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		_ = json.Unmarshal(raw, &out)
		return out
	}
	if g, w := plain(got), plain(want); !reflect.DeepEqual(g, w) {
		a, _ := json.MarshalIndent(g, "", " ")
		b, _ := json.MarshalIndent(w, "", " ")
		t.Errorf("%s не совпадает\nстало %s\nбыло %s", what, a, b)
	}
}
