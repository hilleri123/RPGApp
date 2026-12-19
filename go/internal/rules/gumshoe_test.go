package rules_test

import (
	"encoding/json"
	"strings"
	"testing"

	"rpg/internal/rules"
)

// Что в ходах Gumshoe раньше падало, терялось или считалось неверно.

const stray = "stray" // персонаж, за которого никто не играет

func newCase(t *testing.T, system, key string) *desk {
	d := newDesk(t, key)
	d.system = system
	sheet := func() map[string]any {
		return map[string]any{
			"hit_difficulty": 4, "skills": map[string]any{"health": 8, "stability": 3, "shooting": 5, "weapons": 4, "bureaucracy": 2},
			"tasks": []any{map[string]any{"id": "t1", "description": "Найти дневник", "bonus": 2}}, "bonuses": []any{},
		}
	}
	bag := func(items ...any) []any {
		return []any{map[string]any{"id": "bag", "is_default": true, "items": items}}
	}
	gun := map[string]any{"id": "gun", "name": "Револьвер", "qty": 1, "data": map[string]any{"weapon": map[string]any{"type": "ranged", "damage": "1d6+1"}}}
	vest := map[string]any{"id": "vest", "name": "Жилет", "qty": 1, "data": map[string]any{"armor": map[string]any{"rating": 2, "vs": []any{"ranged"}}}}
	d.scene = plain(t, map[string]any{
		"id": "scene", "data": map[string]any{},
		"characters": []any{
			map[string]any{"id": hero, "name": "Вера", "tags": []any{}, "data": sheet(), "containers": bag(gun)},
			map[string]any{"id": friend, "name": "Борис", "tags": []any{}, "data": sheet(), "containers": bag(vest)},
			map[string]any{"id": stray, "name": "Анна", "tags": []any{}, "data": sheet(), "containers": []any{}},
		},
		"npcs": []any{map[string]any{"id": orc, "name": "Гуль", "tags": []any{}, "data": map[string]any{
			"skills": map[string]any{"health": 4, "shooting": 3}, "armor": 1, "hitThreshold": 3,
			"attacks": []any{map[string]any{"name": "Плевок", "attack_dmg": "1d6", "attack_skill": "shooting"}, map[string]any{"name": "Вой", "attack_dmg": "страх", "attack_skill": "health"}},
		}}},
		"obstacles": []any{map[string]any{"id": "safe", "name": "Сейф", "tags": []any{"hidden"}, "data": map[string]any{
			"investigative_skills": []any{"bureaucracy"}, "base_text": "Закрыт",
			"spends": []any{map[string]any{"id": "c1", "name": "Шифр", "cost": 1, "info": "1-2-3", "purchased_by": []any{"старый"}}, map[string]any{"id": "c2", "name": "Дно", "cost": 2, "info": "двойное", "purchased_by": []any{}}},
		}}},
	})
	return d
}

func (d *desk) skill(id, skill string) any { return dig(d.sheet(id), "skills")[skill] }

func (d *desk) entry() map[string]any { return dig(d.turn, "context", "entry") }

func (d *desk) roll(actor string, total int, input map[string]any) {
	d.Helper()
	d.total = total
	d.do("submit", actor, input)
}

func TestHeroShootsMonster(t *testing.T) {
	d := newCase(t, "gumshoe", "gumshoe.attack")
	d.do("start", player, nil)
	shot := map[string]any{"target_npc_id": orc, "weapon_item_id": "gun", "weapon_mode": "ranged", "skill_points": 2}
	d.refused("submit", "friend", shot, "чужая атака")
	shot["skill_points"] = 6
	d.refused("submit", player, shot, "осталось 5")
	shot["skill_points"] = 2
	d.do("submit", player, shot)
	equal(t, "кто бьёт", d.entry()["attackerCharacterName"], "Вера")
	equal(t, "каким навыком", d.entry()["skill_id"], "shooting")
	d.roll(player, 2, map[string]any{"canvas_seed": "a"})
	equal(t, "текст", d.entry()["result_text"], "Попадание по Гуль: 4 (≥ 3)")
	d.roll(player, 5, map[string]any{"damage_seed": "b"})
	equal(t, "урон", d.entry()["damage_text"], "Урон: [4, 1] +1 = 6 − броня 1 → 5 | HP Гуль: 4 → -1 — цель повержена!")
	d.refused("submit", player, nil, "только мастер")
	equal(t, "до решения мастера очки на месте", d.skill(hero, "shooting"), 5)
	d.do("submit", gm, nil)
	equal(t, "очки", d.skill(hero, "shooting"), 3)
	equal(t, "здоровье", d.skill(orc, "health"), -1)
	equal(t, "теги", sheetOf(d.scene, orc)["tags"], "[dead]")
}

func TestMonsterShootsHero(t *testing.T) {
	d := newCase(t, "ezoterrorists", "gumshoe.attack")
	d.do("start", gm, nil)
	bite := map[string]any{"attacker_npc_id": orc, "target_character_id": friend, "attack_name": "Вой", "weapon_mode": "ranged", "skill_points": 1}
	d.refused("submit", gm, bite, "Не понимаю урон «страх»")
	bite["attack_name"] = "Плевок"
	d.do("submit", gm, bite)
	d.roll(gm, 3, map[string]any{"canvas_seed": "a"})
	d.roll(gm, 6, map[string]any{"damage_seed": "b"})
	d.do("submit", gm, nil)
	equal(t, "жилет принял два", d.skill(friend, "health"), 4)
	equal(t, "NPC потратил очко", d.skill(orc, "shooting"), 2)
}

func TestMissHurtsNobody(t *testing.T) {
	d := newCase(t, "gumshoe", "gumshoe.attack")
	delete(dig(d.sheet(orc), "skills"), "health")
	d.do("start", player, nil)
	d.do("submit", player, map[string]any{"target_npc_id": orc, "weapon_item_id": "gun", "weapon_mode": "ranged"})
	d.roll(player, 2, map[string]any{"canvas_seed": "a"})
	d.do("submit", gm, nil)
	equal(t, "теги", sheetOf(d.scene, orc)["tags"], "[]")
}

func TestContestOverRounds(t *testing.T) {
	d := newCase(t, "gumshoe", "gumshoe.contest")
	d.refused("start", player, nil, "только мастер")
	d.do("start", gm, nil)
	d.do("submit", gm, map[string]any{"skill_id": "shooting", "side_a_character_id": hero, "side_b_character_id": stray})
	d.do("submit", player, map[string]any{"skill_points": 3})
	d.do("submit", gm, map[string]any{"skill_points": 1}) // за Анну никто не играет
	d.roll(player, 3, map[string]any{"canvas_seed": "a"})
	d.refused("submit", player, map[string]any{"canvas_seed": "a"}, "бросаете не вы")
	d.roll(gm, 2, map[string]any{"canvas_seed": "b"})
	d.do("submit", gm, map[string]any{"round_winner": "a", "action": "next_round"})
	d.refused("submit", player, map[string]any{"skill_points": 3}, "осталось 2")
	d.do("submit", player, map[string]any{"skill_points": 2})
	d.do("submit", gm, map[string]any{"skill_points": 0})
	d.roll(player, 3, map[string]any{"canvas_seed": "a"})
	d.roll(gm, 2, map[string]any{"canvas_seed": "b"})
	d.do("submit", gm, map[string]any{"round_winner": "draw", "final_winner": "draw", "action": "finish"})
	equal(t, "очки Веры", d.skill(hero, "shooting"), 0)
	equal(t, "очки Анны", d.skill(stray, "shooting"), 4)
	equal(t, "итог", d.entry()["final_winner"], "draw")
}

func TestTerrify(t *testing.T) {
	d := newCase(t, "trail_of_cthulhu", "gumshoe.terrify")
	d.do("start", gm, nil)
	d.refused("submit", gm, map[string]any{"damage": 0}, "сколько самообладания")
	d.do("submit", gm, map[string]any{"damage": 2, "selected_ids": []string{hero, stray}})
	d.refused("submit", "friend", map[string]any{"seeds": map[string]any{friend: "a"}}, "бросаете не вы")
	d.refused("submit", player, map[string]any{"seeds": map[string]any{}}, "Нарисуйте бросок")
	d.refused("submit", player, map[string]any{"seeds": map[string]any{hero: "a"}, "spentStability": map[string]any{hero: 4}}, "осталось 3")
	d.roll(player, 4, map[string]any{"seeds": map[string]any{hero: "a"}, "spentStability": map[string]any{hero: 1}})
	equal(t, "ждём мастера за Анну", d.turn["stageKey"], "gumshoe.terrify.roll")
	d.roll(gm, 4, map[string]any{"seeds": map[string]any{stray: "b"}})
	d.do("submit", gm, nil)
	equal(t, "Вера потратила очко и устояла", d.skill(hero, "stability"), 2)
	equal(t, "Анна выбросила ровно порог и устояла", d.skill(stray, "stability"), 3)
}

func TestTerrifyHarder(t *testing.T) {
	d := newCase(t, "trail_of_cthulhu", "gumshoe.terrify")
	d.do("start", gm, nil)
	d.refused("submit", gm, map[string]any{"damage": 2, "threshold": 0}, "не меньше единицы")
	d.do("submit", gm, map[string]any{"damage": 2, "threshold": 5, "selected_ids": []string{hero, stray}})
	d.roll(player, 4, map[string]any{"seeds": map[string]any{hero: "a"}, "spentStability": map[string]any{hero: 1}})
	d.roll(gm, 4, map[string]any{"seeds": map[string]any{stray: "b"}})
	d.do("submit", gm, nil)
	equal(t, "Вера дотянула очком до пяти", d.skill(hero, "stability"), 2)
	equal(t, "Анна не дотянула", d.skill(stray, "stability"), 1)
}

func TestInvestigation(t *testing.T) {
	d := newCase(t, "gumshoe", "gumshoe.investigate_obstacle")
	d.do("start", gm, nil)
	d.refused("submit", gm, map[string]any{"character_id": stray, "obstacle_id": "safe"}, "никто не играет")
	d.do("submit", gm, map[string]any{"character_id": hero, "obstacle_id": "safe"})
	secret := func(when string, want bool) {
		t.Helper()
		if raw := marshal(t, d.turn); strings.Contains(raw, "1-2-3") != want || strings.Contains(raw, "двойное") {
			t.Errorf("%s: %s", when, raw)
		}
	}
	secret("до покупки", false)
	ask := func(clue, skill string) map[string]any {
		return map[string]any{"action": "request_spend", "clue_spend_name": clue, "skill_name": skill}
	}
	d.refused("submit", gm, ask("Шифр", "bureaucracy"), "решает сыщик")
	d.refused("submit", player, ask("Шифр", "shooting"), "не поможет")
	d.do("submit", player, ask("Шифр", "bureaucracy"))
	d.do("submit", gm, map[string]any{"decision": "approve"})
	secret("после покупки", true)
	d.refused("submit", player, ask("Шифр", "bureaucracy"), "уже куплена")
	d.refused("submit", player, ask("Дно", "bureaucracy"), "осталось 1")
	d.do("submit", player, map[string]any{"action": "finish"})
	d.do("submit", gm, nil)
	equal(t, "очки", d.skill(hero, "bureaucracy"), 1)
	clues := rules.List(d.sheet("safe")["spends"])
	equal(t, "кто купил", rules.Map(clues[0])["purchased_by"], "[старый "+player+"]")
	equal(t, "содержание цело", rules.Map(clues[1])["info"], "двойное")
}

func TestDialog(t *testing.T) {
	d := newCase(t, "gumshoe", "gumshoe.npc_dialog")
	d.do("start", gm, nil)
	d.refused("submit", gm, map[string]any{"character_ids": []string{hero}, "npc_ids": []string{"нет"}}, "хотя бы один")
	d.do("submit", gm, map[string]any{"character_ids": []string{hero, friend, stray}, "npc_ids": []string{orc}})
	ask := func(who string, cost int) map[string]any {
		return map[string]any{"action": "request_spend", "character_id": who, "skill_name": "bureaucracy", "cost": cost, "note": "слух"}
	}
	d.refused("submit", gm, ask(hero, 3), "столько очков нет")
	d.do("submit", gm, ask(hero, 2))
	d.refused("submit", "friend", map[string]any{"decision": "approve"}, "Решает игрок")
	d.do("submit", player, map[string]any{"decision": "approve"})
	d.do("submit", gm, ask(stray, 1)) // спрашивать некого — разговор идёт дальше
	equal(t, "стадия", d.turn["stageKey"], "gumshoe.npc_dialog.dialog_loop")
	d.do("submit", gm, map[string]any{"action": "finish"})
	d.do("submit", gm, nil)
	equal(t, "очки Веры", d.skill(hero, "bureaucracy"), 0)
	equal(t, "очки Анны", d.skill(stray, "bureaucracy"), 1)
}

func TestTaskBonus(t *testing.T) {
	d := newCase(t, "gumshoe_with_tasks", "gumshoe.task_bonus")
	d.refused("start", gm, nil, "просит игрок")
	d.do("start", player, nil)
	d.refused("submit", "friend", map[string]any{"action": "close"}, "чужое задание")
	d.do("submit", player, map[string]any{"task_id": "t1"})
	d.refused("submit", player, map[string]any{"decision": "approve"}, "только мастер")
	d.do("submit", gm, map[string]any{"decision": "approve", "comment": "молодец"})
	got := rules.Map(rules.List(d.sheet(hero)["bonuses"])[0])
	equal(t, "бонус", got["description"], "Найти дневник")
	equal(t, "очки", got["bonus"], 2)
	d.do("submit", player, map[string]any{"action": "close"})
	equal(t, "ход закрыт", d.turn["status"], "completed")
}

func TestReportOfGumshoe(t *testing.T) {
	shot := newCase(t, "gumshoe", "gumshoe.attack")
	shot.do("start", player, nil)
	shot.do("submit", player, map[string]any{"target_npc_id": orc, "weapon_item_id": "gun", "weapon_mode": "ranged"})
	shot.roll(player, 2, map[string]any{"canvas_seed": "рисунок"})
	shot.do("submit", gm, nil)
	search := newCase(t, "gumshoe", "gumshoe.investigate_obstacle")
	search.do("start", gm, nil)
	search.do("submit", gm, map[string]any{"character_id": hero, "obstacle_id": "safe"})
	search.do("submit", player, map[string]any{"action": "request_spend", "clue_spend_name": "Шифр", "skill_name": "bureaucracy"})
	search.do("submit", gm, map[string]any{"decision": "approve"})
	search.do("submit", player, map[string]any{"action": "finish"})
	search.do("submit", gm, nil)
	task := newCase(t, "gumshoe_with_tasks", "gumshoe.task_bonus")
	task.do("start", player, nil)
	task.do("submit", player, map[string]any{"action": "close"})

	ask := rules.Summary{System: "gumshoe_with_tasks", Names: rules.Names{hero: "Вера"}}
	for _, d := range []*desk{shot, search, task} {
		var wf *rules.Workflow
		if err := rules.Decode(d.turn, &wf); err != nil {
			t.Fatal(err)
		}
		ask.Actions = append(ask.Actions, rules.Played{ActionKey: d.key, Workflow: wf})
	}
	ask.Characters = []rules.Object{{Data: map[string]any{
		"skills": map[string]any{"health": 5, "stability": 7}, "initial_skills": map[string]any{"health": 8}, "injuries": []any{map[string]any{"text": "Порез"}},
	}}}
	told, err := book().Tell(ask)
	if err != nil {
		t.Fatal(err)
	}
	equal(t, "атака", *told.Actions[0], "{Атака: Вера → Гуль [Промах по Гуль: 2 (< 3)] [рисунок]}")
	equal(t, "расследование", *told.Actions[1], "{Расследование: Сейф [Вера, Бюрократия −1: Шифр — 1-2-3] []}")
	if told.Actions[2] != nil {
		t.Error("личные задания — тайна")
	}
	equal(t, "персонаж", told.Characters[0], "[[Здоровье 5 из 8] [Самообладание 7] [Раны Порез]]")
}

func TestPrintGumshoe(t *testing.T) {
	d := newCase(t, "gumshoe", "")
	ask := struct {
		System string          `json:"system"`
		Cards  []rules.Printed `json:"cards"`
	}{System: "gumshoe", Cards: []rules.Printed{
		{Entity: "character", Data: d.sheet(hero)}, {Entity: "npc", Data: d.sheet(orc)}, {Entity: "obstacle", Data: d.sheet("safe")},
		{Entity: "item", Data: map[string]any{"tags": []any{"<b>"}, "weapon": map[string]any{"type": "melee", "damage": "1d6"}}},
		{Entity: "item", Data: map[string]any{"weapon": "нож"}}, {Entity: "location"},
	}}
	got, err := book().Print(ask)
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []string{"Бюрократия</td><td>2", "Плевок</td><td>Стрельба</td><td>1d6", "Шифр</td>", "&lt;b&gt;"} {
		if !strings.Contains(got[i], want) {
			t.Errorf("нет «%s» в %s", want, got[i])
		}
	}
	equal(t, "испорченная карточка и локация", strings.Join(got[4:], ""), "")
	// Те же листы, на которых проверялись прежние правила: блок не падает ни на одном.
	for _, c := range oldCards(t, "gumshoe_cards.json.gz") {
		if c.Kind == "dump.html" {
			if _, err := book().Print(struct {
				System string          `json:"system"`
				Cards  []rules.Printed `json:"cards"`
			}{c.System, []rules.Printed{{Entity: c.Entity, Data: dig(c.Payload, "data")}}}); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func marshal(t *testing.T, value any) string {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}
