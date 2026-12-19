package rules_test

import (
	"cmp"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"rpg/internal/rules"
)

// Что в ходе Dungeon World раньше терялось или считалось неверно.

const hero, friend, orc = "bran", "lina", "orc"

// desk — стол с двумя персонажами и NPC: шаги идут один за другим, а изменения сразу ложатся на листы.
type desk struct {
	*testing.T
	scene map[string]any
	turn  map[string]any
	key   string
	// system — правила стола, пусто — Dungeon World.
	system string
	// starter — кто начал ход.
	starter string
	total   int // что выпадет в следующем броске
}

func newDesk(t *testing.T, key string) *desk {
	sheet := func(resources ...any) map[string]any {
		stats := map[string]any{"str": 16, "dex": 12, "con": 12, "int": 10, "wis": 10, "cha": 10}
		return map[string]any{
			"playbook": "fighter", "level": 1, "hp": 20, "max_hp": 20, "armor_cache": 1, "stats": stats, "debilities": []any{},
			"stat_modifiers": map[string]any{"str": 2, "dex": 0, "con": 0, "int": 0, "wis": 0, "cha": 0},
			"state":          map[string]any{"resources": resources},
		}
	}
	forward := map[string]any{"spec_id": "forward", "amount": 1} // записан старыми правилами: без id
	return &desk{T: t, key: key, scene: plain(t, map[string]any{
		"id": "scene", "data": map[string]any{},
		"characters": []any{
			map[string]any{"id": hero, "name": "Бран", "tags": []any{}, "data": sheet(forward)},
			map[string]any{"id": friend, "name": "Лина", "tags": []any{}, "data": sheet()},
		},
		"npcs": []any{map[string]any{"id": orc, "name": "Орк", "tags": []any{}, "data": map[string]any{"hp": 10, "hp_current": 10, "armor": 1}}},
	})}
}

func (d *desk) try(kind, actor string, input map[string]any) rules.Response {
	d.Helper()
	if kind == "start" {
		d.starter = actor
	}
	var request rules.Request
	err := rules.Decode(map[string]any{
		"system": cmp.Or(d.system, "dungeon_world"), "kind": kind, "actionKey": d.key, "actorUserId": actor, "input": input,
		"participants": map[string]any{"gmUserId": gm, "initiatorUserId": d.starter}, "scene": d.scene, "workflow": d.turn,
		"links": map[string]any{"characterToUserId": map[string]any{hero: player, friend: "friend"}},
	}, &request)
	if err != nil {
		d.Fatal(err)
	}
	got, err := book().Run(request)
	if err == nil && len(got.Need) > 0 {
		request.Rolls = map[string]rules.Roll{}
		for _, ask := range got.Need {
			request.Rolls[ask.ID] = rules.Roll{Expression: ask.Expression, Dice: []int{d.total - 1, 1}, Sides: []int{6, 6}, Total: d.total}
		}
		got, err = book().Run(request)
	}
	if err != nil {
		d.Fatal(err)
	}
	return got
}

func (d *desk) do(kind, actor string, input map[string]any) {
	d.Helper()
	got := d.try(kind, actor, input)
	if !got.OK {
		d.Fatalf("%s от %s: %v", kind, actor, got.Issues)
	}
	d.turn = plain(d.T, got.Workflow)
	for _, op := range got.Operations {
		if op["op"] == "chronicle.add" {
			continue
		}
		if err := apply(d.scene, plain(d.T, op)); err != nil {
			d.Fatal(err)
		}
	}
}

func (d *desk) refused(kind, actor string, input map[string]any, text string) {
	d.Helper()
	if got := d.try(kind, actor, input); got.OK || !strings.Contains(got.Issues[0].Message, text) {
		d.Fatalf("ждали отказ «%s», а вышло: %v %v", text, got.OK, got.Issues)
	}
}

func (d *desk) sheet(id string) map[string]any { return dig(sheetOf(d.scene, id), "data") }

// lines — строки заявки, как их держит экран: правка копии ход не меняет.
func (d *desk) lines() []any {
	return rules.List(plain(d.T, dig(d.turn, "stageData", "stages", onChanges))["lines"])
}

const onChanges = "perform_move.change_manifest"

func (d *desk) send(actor string, lines ...any) {
	d.Helper()
	d.do("patch", actor, map[string]any{"_stageKey": onChanges, "lines": lines})
}

func (d *desk) throw(id string, total int) {
	d.Helper()
	d.total = total
	d.do("patch", gm, map[string]any{"_stageKey": onChanges, "commit_roll": map[string]any{"id": id, "roll_seed": "рисунок"}})
}

func (d *desk) finish() { d.Helper(); d.do("submit", gm, map[string]any{"_stageKey": onChanges}) }

func damage(id, kind, target, formula string, more ...any) map[string]any {
	payload := map[string]any{"source_kind": "world", "damage_expr": formula, "hp_effect": "damage", "ignore_armor": true}
	for i := 0; i < len(more); i += 2 {
		payload[more[i].(string)] = more[i+1]
	}
	return map[string]any{"id": id, "kind": "damage", "status": "needs_roll", "target": map[string]any{"kind": kind, "id": target}, "payload": payload}
}

func resource(id, kind, target string, amount int) map[string]any {
	return map[string]any{
		"id": id, "kind": "resource_grant", "status": "draft", "target": map[string]any{"kind": kind, "id": target},
		"payload": map[string]any{"spec_id": "forward", "amount": amount},
	}
}

func equal(t *testing.T, what string, got, want any) {
	t.Helper()
	if a, b := fmt.Sprint(got), fmt.Sprint(want); a != b {
		t.Errorf("%s: %s, а должно быть %s", what, a, b)
	}
}

func TestHitsOnOneTargetAddUp(t *testing.T) {
	d := newDesk(t, "issue_changes")
	d.do("start", gm, nil)
	d.send(gm, damage("a", "npc", orc, "d6"), damage("b", "npc", orc, "к6"), damage("c", "npc", orc, "5", "half_damage", true))
	d.throw("a", 4)
	d.throw("b", 3)
	d.throw("c", 0)
	d.finish()
	equal(t, "здоровье орка", d.sheet(orc)["hp_current"], 10-4-3-2)
}

func TestDamageAndForwardInOneTurn(t *testing.T) {
	d := newDesk(t, "issue_changes")
	d.do("start", gm, nil)
	// Бросает Лина: достаётся ей, а бьёт окружение.
	d.send(gm, damage("a", "npc", orc, "2к4+1"), resource("f", "character", friend, 1))
	d.throw("a", 5)
	d.send(gm, append(d.lines(), damage("b", "character", friend, "3"))...)
	d.do("patch", "friend", map[string]any{"_stageKey": onChanges, "commit_roll": map[string]any{"id": "b", "roll_seed": "рисунок"}})
	d.finish()
	equal(t, "здоровье орка", d.sheet(orc)["hp_current"], 4)
	equal(t, "здоровье Лины", d.sheet(friend)["hp"], 17)
	got := rules.List(dig(d.sheet(friend), "state")["resources"])
	if len(got) != 1 || rules.Text(rules.Map(got[0])["id"]) == "" {
		t.Fatalf("forward без id потом не потратить: %v", got)
	}
}

func TestZeroDamageStaysZero(t *testing.T) {
	d := newDesk(t, "issue_changes")
	d.do("start", gm, nil)
	d.send(gm, damage("a", "npc", orc, "d10-2"))
	d.throw("a", 2)
	d.finish()
	equal(t, "здоровье орка", d.sheet(orc)["hp_current"], 10)
}

func TestHealedNPCIsAlive(t *testing.T) {
	d := newDesk(t, "issue_changes")
	d.do("start", gm, nil)
	d.send(gm, damage("a", "npc", orc, "50"))
	d.throw("a", 0)
	d.finish()
	equal(t, "теги убитого", sheetOf(d.scene, orc)["tags"], "[dead]")

	d.turn = nil
	d.do("start", gm, nil)
	d.send(gm, damage("a", "npc", orc, "4", "hp_effect", "heal"))
	d.throw("a", 0)
	d.finish()
	equal(t, "здоровье вылеченного", d.sheet(orc)["hp_current"], 4)
	equal(t, "теги вылеченного", sheetOf(d.scene, orc)["tags"], "[]")
}

func TestBadLinesAreRefusedAtOnce(t *testing.T) {
	d := newDesk(t, "issue_changes")
	d.do("start", gm, nil)
	for text, line := range map[string]any{
		"только персонажу": resource("f", "npc", orc, 1),
		"Не понимаю":       damage("a", "npc", orc, "к8 огнём"),
		"к кому относится": damage("a", "npc", "", "к8"),
	} {
		d.refused("patch", gm, map[string]any{"_stageKey": onChanges, "lines": []any{line}}, text)
	}
}

func TestNegativeForwardTakesAway(t *testing.T) {
	d := newDesk(t, "issue_changes")
	d.do("start", gm, nil)
	d.send(gm, resource("f", "character", hero, -1))
	d.finish()
	equal(t, "ресурсы", dig(d.sheet(hero), "state")["resources"], "[]")
}

// toRoll доводит ход до броска: один forward потрачен.
func toRoll(d *desk, move, stat string) {
	d.Helper()
	d.do("start", player, nil)
	d.do("submit", player, map[string]any{
		"_stageKey": "perform_move.declare", "move_ids": []string{move}, "stat_id": stat, "consume_bonus_ids": []string{"resources:0"},
	})
	d.do("submit", player, map[string]any{"_stageKey": "perform_move.aid", "request_aid": false})
}

func TestForwardChangesOutcome(t *testing.T) {
	d := newDesk(t, "perform_move")
	toRoll(d, "go_aggro", "str")
	d.total = 7 // +2 силы и +1 forward
	d.do("submit", player, map[string]any{"_stageKey": "perform_move.roll", "roll_seed": "рисунок"})
	roll := dig(d.turn, "context", "entry", "roll")
	equal(t, "итог", roll["total"], 10)
	equal(t, "исход", roll["outcome"], "hit_10_plus")
	equal(t, "forward сгорел", dig(d.sheet(hero), "state")["resources"], "[]")
}

func TestPlayersLinesWaitForMaster(t *testing.T) {
	d := newDesk(t, "perform_move")
	toRoll(d, "go_aggro", "str")
	d.total = 7
	d.do("submit", player, map[string]any{"_stageKey": "perform_move.roll", "roll_seed": "рисунок"})
	status := func() string { return rules.Text(rules.Map(d.lines()[0])["status"]) }

	d.send(player, damage("a", "npc", orc, "к10", "source_kind", "character", "source_id", hero))
	equal(t, "строка игрока", status(), "pending")
	d.refused("submit", gm, map[string]any{"_stageKey": onChanges}, "ещё не подтвердил")

	// Мастер добавил своё: чужая заявка от этого не подтверждается.
	d.send(gm, append(d.lines(), resource("f", "character", friend, 1))...)
	equal(t, "после правки мастера", status(), "pending")

	lines := d.lines()
	rules.Map(lines[0])["status"] = "needs_roll"
	d.send(gm, lines...)
	equal(t, "после подтверждения", status(), "needs_roll")

	// Итог броска игрок себе не впишет.
	lines = d.lines()
	rules.Map(lines[0])["status"] = "rolled"
	dig(lines[0], "payload")["total_final"] = 99
	d.send(player, lines...)
	equal(t, "после подделки", status(), "needs_roll")
	if text, _ := json.Marshal(d.lines()); strings.Contains(string(text), "99") {
		t.Error("игрок вписал себе урон")
	}
}

func TestDamageRollIsInTheJournal(t *testing.T) {
	d := newDesk(t, "issue_changes")
	d.do("start", gm, nil)
	d.send(gm, damage("a", "npc", orc, "к10+1", "source_kind", "character", "source_id", hero))
	d.total = 7
	answer := d.try("patch", player, map[string]any{"_stageKey": onChanges, "commit_roll": map[string]any{"id": "a", "roll_seed": "рисунок"}})
	if len(answer.LogEvents) != 1 {
		t.Fatalf("строк в журнале %d", len(answer.LogEvents))
	}
	row := answer.LogEvents[0]
	equal(t, "вид", row["log_type"], "roll")
	equal(t, "сумма с прибавкой", row["total"], 8)
	if title := rules.Text(row["title"]); !strings.Contains(title, "урон к10+1") {
		t.Errorf("название %q", title)
	}
}

func TestPlayerSkipsOwnLine(t *testing.T) {
	d := newDesk(t, "perform_move")
	toRoll(d, "go_aggro", "str")
	d.total = 7
	d.do("submit", player, map[string]any{"_stageKey": "perform_move.roll", "roll_seed": "рисунок"})
	d.send(player, damage("a", "npc", orc, "к10", "source_kind", "character", "source_id", hero))
	d.send(gm, append(d.lines(), damage("b", "character", hero, "к6", "source_kind", "npc", "source_id", orc))...)
	lines := d.lines()
	for _, line := range lines {
		rules.Map(line)["status"] = "skipped"
	}
	d.send(player, lines...)
	equal(t, "своя строка", rules.Map(d.lines()[0])["status"], "skipped")
	equal(t, "строка мастера", rules.Map(d.lines()[1])["status"], "needs_roll")
}

func TestSkippedGrantIsNotGiven(t *testing.T) {
	d := newDesk(t, "issue_changes")
	d.do("start", gm, nil)
	line := resource("f", "character", friend, 1)
	line["status"] = "skipped"
	d.send(gm, line)
	d.finish()
	equal(t, "выдано ресурсов", len(rules.List(dig(d.sheet(friend), "state")["resources"])), 0)
}
