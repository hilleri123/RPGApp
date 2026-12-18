package rules_test

import (
	"slices"
	"strings"
	"testing"

	"rpg/internal/rules"
)

// Отличия от прежних ответов — только намеренные, и каждое названо.
func TestMovesOfJohn(t *testing.T) {
	replay(t, "john_moves.json.gz", func(w *walk, step *walkStep, was, now map[string]any) bool {
		bare(was)
		bare(now)
		delete(now, "журнал") // броски и смена голоса теперь видны в журнале
		entry := dig(step.Workflow, "context", "entry")
		if n := rules.Int(entry["spend_tokens"]); n < 0 || n > rules.Int(entry["available_tokens"]) {
			return true // прежде тратили больше жетонов, чем есть, или меньше нуля
		}
		if step.OK && now["ok"] == false {
			return slices.ContainsFunc([]string{
				// Заявить действие мог кто угодно и с чужой профессией, а ничью на d20 можно было подтвердить.
				"Заявляет тот", "нет профессии", "снова поровну", "ни у кого нет жетонов",
			}, func(reason string) bool { return strings.Contains(rules.Text(now["отказ"]), reason) })
		}
		if !step.OK && now["ok"] == true {
			return step.Actor == master // за голос без игрока решает мастер: прежде на нём ход вставал
		}
		before, after := dig(was, "ход", "context"), dig(now, "ход", "context")
		if scene := "лист " + rules.Text(w.Scene["id"]); entry["gm_approved"] == false {
			delete(was, scene) // отклонённая заявка больше не отнимает у голоса Джона
			delete(now, scene)
		}
		for _, context := range []map[string]any{before, after} {
			delete(context, "currentIndex") // вне броска d20 очередь ничего не значит
		}
		return false
	})
}

func newJohn(t *testing.T, key string, active any) *desk {
	d := newDesk(t, key)
	d.system = "everyone_is_john"
	voice := func(id, name string, tokens int) any {
		return map[string]any{"id": id, "name": name, "tags": []any{}, "data": map[string]any{"profession": "Повар", "tokens": tokens}}
	}
	d.scene = plain(t, map[string]any{
		"id": "scene", "data": map[string]any{"character_id": active, "buff": 2},
		"characters": []any{voice(hero, "Голод", 5), voice(friend, "Страх", 5), voice(stray, "Лень", 3), voice("пусто", "Скука", 0)},
	})
	return d
}

func TestVoicesBidForJohn(t *testing.T) {
	d := newJohn(t, "grudge.roll_initiative", nil)
	d.refused("start", player, nil, "только мастер")
	d.do("start", gm, nil)
	d.refused("submit", player, map[string]any{"spend_tokens": 6}, "от 0 до 5")
	d.do("submit", player, map[string]any{"spend_tokens": 1})
	d.do("submit", player, map[string]any{"spend_tokens": 3}) // передумать можно, пока ставят другие
	d.do("submit", "friend", map[string]any{"spend_tokens": 3})
	d.do("submit", gm, map[string]any{"spend_tokens": 1}) // за Лень никто не играет
	d.refused("submit", "friend", map[string]any{"canvas_seed": "a"}, "бросаете не вы")
	d.roll(player, 9, map[string]any{"canvas_seed": "a"})
	d.roll("friend", 9, map[string]any{"canvas_seed": "b"})
	d.refused("submit", gm, map[string]any{"action": "confirm"}, "снова поровну")
	d.do("submit", gm, map[string]any{"action": "reroll"})
	d.roll(player, 9, map[string]any{"canvas_seed": "a"})
	d.roll("friend", 12, map[string]any{"canvas_seed": "b"})
	d.do("submit", gm, map[string]any{"action": "confirm"})
	d.do("submit", gm, nil)
	equal(t, "управляет", d.sheet("scene")["character_id"], friend)
	equal(t, "перевес", d.sheet("scene")["buff"], 0)
	equal(t, "жетоны победителя", d.sheet(friend)["tokens"], 2)
	equal(t, "жетоны второго", d.sheet(hero)["tokens"], 5)
	entry := told(t, d, rules.Names{})
	equal(t, "итоги", entry.Title+" | "+entry.Lines[0], "Джоном управляет Страх | Ставки: Страх — 3, d20: 12; Голод — 3, d20: 9; Лень — 1")
}

func told(t *testing.T, d *desk, names rules.Names) *rules.Entry {
	t.Helper()
	var flow rules.Workflow
	if err := rules.Decode(d.turn, &flow); err != nil {
		t.Fatal(err)
	}
	got, err := book().Tell(rules.Summary{System: d.system, Names: names, Actions: []rules.Played{{ActionKey: d.key, Workflow: &flow}}})
	if err != nil || got.Actions[0] == nil {
		t.Fatalf("итогов нет: %v", err)
	}
	return got.Actions[0]
}

func TestJohnActs(t *testing.T) {
	d := newJohn(t, "everyone_is_john.perform_action", hero)
	declare := map[string]any{"description": "Украсть сыр", "spend_tokens": 2, "has_profession": true}
	d.refused("start", "friend", nil, "управляет Джоном")
	d.do("start", gm, nil)
	d.refused("submit", "friend", declare, "Заявляет тот")
	d.refused("submit", player, map[string]any{"spend_tokens": 6}, "осталось 5")
	d.do("submit", player, declare)
	d.do("submit", gm, map[string]any{"decision": "return", "comment": "Какой сыр?"})
	d.do("submit", player, declare)
	d.do("submit", gm, map[string]any{"decision": "approve"})
	d.total = 7 // выпадет 6 и 1
	d.do("submit", player, map[string]any{"canvas_seed": "a"})
	equal(t, "кубиков", d.entry()["dice_count"], 3+4+2*2)
	d.do("submit", gm, nil)
	equal(t, "жетоны", d.sheet(hero)["tokens"], 3)
	equal(t, "управляет", d.sheet("scene")["character_id"], hero)
	equal(t, "итоги", told(t, d, nil).Lines[0], "2к6: 6, 1 — успех (профессия «Повар», жетонов поставлено 2)")
}

func TestJohnFailsAndRejected(t *testing.T) {
	d := newJohn(t, "everyone_is_john.perform_action", stray) // играет мастер
	d.do("start", gm, nil)
	d.do("submit", gm, map[string]any{"spend_tokens": 1})
	d.do("submit", gm, map[string]any{"decision": "reject"})
	d.do("submit", gm, nil)
	equal(t, "после отказа мастера управляет", d.sheet("scene")["character_id"], stray)

	d.turn = nil
	d.do("start", gm, nil)
	d.do("submit", gm, map[string]any{"spend_tokens": 1})
	d.do("submit", gm, map[string]any{"decision": "approve", "dice_override": 2})
	d.roll(gm, 4, map[string]any{"canvas_seed": "a"})
	d.do("submit", gm, nil)
	equal(t, "после провала управляет", d.sheet("scene")["character_id"], nil)
	equal(t, "жетоны после провала", d.sheet(stray)["tokens"], 3)
}
