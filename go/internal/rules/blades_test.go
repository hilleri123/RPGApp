package rules_test

import (
	"strings"
	"testing"

	"rpg/internal/rules"
)

func newScore(t *testing.T) *desk {
	d := newDesk(t, "blades.roll_action")
	d.system = "blades_in_the_dark"
	scoundrel := func(id, name string, stress int, traumas ...any) any {
		return map[string]any{
			"id": id, "name": name, "tags": []any{},
			"data":       map[string]any{"stress": stress, "traumas": traumas, "actions": map[string]any{"prowl": 2, "finesse": 1, "hunt": 0}},
			"containers": []any{map[string]any{"id": "bag-" + id, "items": []any{map[string]any{"id": "knife-" + id, "name": "Нож"}}}},
		}
	}
	d.scene = plain(t, map[string]any{
		"id": "scene", "data": map[string]any{"mode": "travel"},
		"characters": []any{scoundrel(hero, "Ворон", 0), scoundrel(friend, "Искра", 8, "cold"), scoundrel(stray, "Тень", 0)},
	})
	return d
}

// toPosition доводит ход до выбора кубиков.
func toPosition(d *desk) {
	d.Helper()
	d.do("start", player, nil)
	d.do("submit", player, map[string]any{"character_id": hero, "action": "prowl", "item_id": "knife-" + hero})
	d.do("submit", gm, map[string]any{"position": "risky", "effect": "standard", "consequence_hint": "Заметит стража"})
}

func (d *desk) stage(want string) {
	d.Helper()
	equal(d.T, "стадия", d.turn["stageKey"], want)
}

func (d *desk) context() map[string]any { return dig(d.turn, "context") }

func TestScoundrelSneaks(t *testing.T) {
	d := newScore(t)
	d.do("start", player, nil)
	d.refused("submit", player, map[string]any{"character_id": friend, "action": "prowl"}, "не ваш персонаж")
	d.refused("submit", player, map[string]any{"character_id": hero, "action": "летать"}, "Выберите действие")
	d.refused("submit", player, map[string]any{"character_id": hero, "action": "prowl", "item_id": "knife-" + friend}, "нет этого предмета")
	d.turn = nil
	toPosition(d)
	d.refused("submit", "friend", nil, "решает игрок персонажа «Ворон»")
	d.refused("submit", player, map[string]any{"push": true, "devils_bargain": true}, "вместе нельзя")
	d.do("submit", player, map[string]any{"push": true, "help": true, "helper_character_id": friend})
	d.refused("submit", player, map[string]any{"accept_help": true}, "игрок персонажа «Искра»")
	d.do("submit", "friend", map[string]any{"accept_help": true})
	equal(t, "до броска стресса нет", d.sheet(hero)["stress"], 0)

	d.total = 5 // выпадет 4 и 1
	d.do("submit", player, map[string]any{"canvas_seed": "a"})
	equal(t, "кубиков", dig(d.context(), "roll")["pool"], 4)
	equal(t, "исход", dig(d.context(), "roll")["outcome"], "mixed")
	equal(t, "особое усилие", d.sheet(hero)["stress"], 2)
	equal(t, "помощь переполнила стресс", d.sheet(friend)["stress"], 0)

	d.do("submit", player, map[string]any{"choice": "resist"})
	d.refused("submit", gm, map[string]any{"attribute": "prowess", "canvas_seed": "b"}, "решает игрок")
	d.total = 4 // 3 и 1
	d.do("submit", player, map[string]any{"attribute": "prowess", "canvas_seed": "b"})
	equal(t, "кубиков сопротивления", dig(d.context(), "resist")["pool"], 2)
	equal(t, "стресс", d.sheet(hero)["stress"], 2+6-3)

	d.refused("submit", player, nil, "только мастер")
	d.refused("submit", gm, nil, "Выберите травму: Искра")
	d.refused("submit", gm, map[string]any{"traumas": map[string]any{friend: "cold"}}, "уже есть")
	d.do("submit", gm, map[string]any{"traumas": map[string]any{friend: "soft"}, "summary": "Прошёл по крыше"})
	equal(t, "травмы", d.sheet(friend)["traumas"], "[cold soft]")
	equal(t, "итоги", strings.Join(told(t, d, nil).Lines, "\n"), strings.Join([]string{
		"Позиция: рискованно, эффект: обычный. Выпало 4, 1 — успех с последствиями",
		"Помогает Искра", "Сопротивление (Проворство): выпало 3, 1, стресс +3", "Искра получает травму: Тряпка", "Прошёл по крыше",
	}, "\n"))
}

func TestHelpDeclinedAndBack(t *testing.T) {
	d := newScore(t)
	toPosition(d)
	d.do("submit", player, map[string]any{"help": true, "helper_character_id": friend, "devils_bargain": true})
	d.do("submit", "friend", map[string]any{"accept_help": false})
	d.stage("player_add_mods")
	equal(t, "кто отказался", dig(d.context(), "mods")["declined_by"], "Искра")
	d.do("submit", player, map[string]any{"help": true, "helper_character_id": stray})
	d.do("submit", gm, map[string]any{"accept_help": true}) // за Тень отвечает мастер
	d.do("submit", player, map[string]any{"choice": "back"})
	d.do("submit", player, map[string]any{"choice": "back"})
	d.stage("choose_action")
	equal(t, "передумал бесплатно", d.sheet(stray)["stress"], 0)
}

func TestDiceOfScoundrel(t *testing.T) {
	for _, c := range []struct {
		action   string
		total    int // первая кость на единицу меньше, вторая — 1
		outcome  string
		best     int
		goesOver string
	}{
		{"prowl", 7, "good", 6, "wrap_up"},
		{"prowl", 4, "bad", 3, "mitigate"},
		{"hunt", 7, "bad", 1, "mitigate"}, // без кубиков берут худший
	} {
		d := newScore(t)
		d.do("start", gm, nil)
		d.do("submit", gm, map[string]any{"character_id": stray, "action": c.action})
		d.do("submit", gm, map[string]any{"position": "desperate", "effect": "great"})
		d.do("submit", gm, nil)
		d.roll(gm, c.total, map[string]any{"canvas_seed": "a"})
		equal(t, c.action, dig(d.context(), "roll")["outcome"], c.outcome)
		equal(t, "лучший", dig(d.context(), "roll")["best"], c.best)
		d.stage(c.goesOver)
	}
}

func TestCriticalResistClearsStress(t *testing.T) {
	var request rules.Request
	err := rules.Decode(map[string]any{
		"system": "blades_in_the_dark", "kind": "submit", "actionKey": "blades.roll_action", "actorUserId": player,
		"participants": map[string]any{"gmUserId": gm, "initiatorUserId": player},
		"scene":        map[string]any{"id": "scene", "characters": []any{map[string]any{"id": hero, "data": map[string]any{"stress": 4, "actions": map[string]any{"prowl": 1, "wreck": 1}}}}},
		"workflow":     map[string]any{"status": "active", "stageKey": "resist", "context": map[string]any{"character_id": hero, "player_user_id": player}},
		"input":        map[string]any{"attribute": "prowess", "canvas_seed": "a"},
		"rolls":        map[string]any{"resist": map[string]any{"dice": []int{6, 6}}},
	}, &request)
	if err != nil {
		t.Fatal(err)
	}
	got, err := book().Run(request)
	if err != nil || !got.OK {
		t.Fatal(err, got.Issues)
	}
	equal(t, "стресс", got.Operations[0]["value"], 3)
}

func TestCardsOfBlades(t *testing.T) {
	check := func(entity string, data map[string]any) map[string]any {
		t.Helper()
		got, err := book().Card(rules.Card{System: "blades_in_the_dark", Entity: entity, Kind: "validate", Data: data})
		if err != nil {
			t.Fatal(err)
		}
		return plain(t, got)
	}
	blank, err := book().Card(rules.Card{System: "blades_in_the_dark", Entity: "character", Kind: "init"})
	if err != nil {
		t.Fatal(err)
	}
	if got := check("character", plain(t, blank)); got["ok"] != true {
		t.Fatalf("новый персонаж не сохраняется: %v", got["issues"])
	}
	got := check("character", map[string]any{
		"playbookId": "lurk", "actions": map[string]any{"prowl": 2, "finesse": "1"}, "load": "heavy", "traumas": []any{"cold"},
		"harm": map[string]any{"l1": []any{" ушиб "}, "l3": ""},
	})
	data := dig(got, "result", "data")
	equal(t, "атрибут", dig(data, "derived", "attributes")["prowess"], 2)
	equal(t, "нагрузка", dig(data, "derived")["loadValue"], 6)
	equal(t, "раны", dig(data, "harm")["l1"], "[ушиб <nil>]")
	equal(t, "прочие действия", dig(data, "actions")["sway"], 0)
	for text, data := range map[string]map[string]any{
		"Неизвестное действие": {"actions": map[string]any{"fly": 1}},
		"от 0 до 4":             {"actions": map[string]any{"prowl": 5}},
		"нет способности":       {"playbookId": "lurk", "abilities": []any{"rokovka"}},
		"Неизвестный плейбук":   {"playbookId": "bard"},
		"дважды":                {"traumas": []any{"cold", "cold"}},
		"помещается ран":        {"harm": map[string]any{"l1": []any{"а", "б", "в"}}},
		"Неизвестная нагрузка":  {"load": "пёрышко"},
		"Поле заполнено не так": {"stress": "много"},
	} {
		if got := check("character", data); got["ok"] != false || !strings.Contains(marshal(t, got["issues"]), text) {
			t.Errorf("ждали «%s», а вышло %v", text, got["issues"])
		}
	}
	if got := check("item", map[string]any{"tags": []any{" нож ", "нож"}, "quality": nil}); marshal(t, dig(got, "result", "data")) != `{"quality":null,"tags":["нож"]}` {
		t.Errorf("предмет: %v", got)
	}
	if got := check("scene", map[string]any{}); dig(got, "result", "data")["mode"] != "travel" {
		t.Errorf("сцена: %v", got)
	}
}

func TestRestHasNoDeeds(t *testing.T) {
	for mode, want := range map[string]int{"rest": 1, "travel": 2} { // свободный бросок есть всегда
		got, err := book().Offered("blades_in_the_dark", &rules.Scene{Data: map[string]any{"mode": mode}})
		if err != nil || len(got["player"]) != want {
			t.Errorf("%s: %v %v", mode, got["player"], err)
		}
	}
}

func TestPrintBladesAndJohn(t *testing.T) {
	for system, data := range map[string]map[string]any{
		"blades_in_the_dark": {"playbookId": "lurk", "actions": map[string]any{"prowl": 2}, "stress": 3, "harm": map[string]any{"l3": "<рука>"}},
		"everyone_is_john":   {"profession": "Повар", "tokens": 5},
	} {
		var ask struct {
			System string          `json:"system"`
			Cards  []rules.Printed `json:"cards"`
		}
		ask.System, ask.Cards = system, []rules.Printed{{Entity: "character", Data: data}, {Entity: "item", Data: map[string]any{}}}
		got, err := book().Print(ask)
		if err != nil || got[1] != "" {
			t.Fatal(got, err)
		}
		for _, text := range map[string][]string{"blades_in_the_dark": {"Проныра", "Скрытность 2", "3 из 9", "&lt;рука&gt;"}, "everyone_is_john": {"Повар", "5"}}[system] {
			if !strings.Contains(got[0], text) {
				t.Errorf("%s: нет «%s» в %s", system, text, got[0])
			}
		}
	}
}
