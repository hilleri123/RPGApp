package rules_test

import (
	"compress/gzip"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"rpg/internal/rules"
)

type oldCard struct {
	System  string         `json:"system"` // пусто — Dungeon World
	Kind    string         `json:"kind"`
	Entity  string         `json:"entity"`
	Payload map[string]any `json:"payload"`
	Context map[string]any `json:"context"`
	Was     any            `json:"was"`
}

func oldCards(t *testing.T, name string) (out []oldCard) {
	t.Helper()
	file, err := os.Open("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	unzipped, err := gzip.NewReader(file)
	if err != nil {
		t.Fatal(err)
	}
	var all struct {
		Shared []any `json:"shared"`
		Walks  []any `json:"walks"`
	}
	if err := json.NewDecoder(unzipped).Decode(&all); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(unpack(all.Walks, all.Shared))
	if err == nil {
		err = json.Unmarshal(raw, &out)
	}
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// Карточки, списки ходов и строки итогов — такие же, как отвечали прежние правила.
func TestCardsOfDungeonWorld(t *testing.T) {
	b := book()
	for i, c := range oldCards(t, "dungeon_world_cards.json.gz") {
		t.Run(fmt.Sprintf("%s-%s-%d", c.Kind, c.Entity, i), func(t *testing.T) {
			was, now := c.Was, any(nil)
			data := dig(c.Payload, "data")
			switch c.Kind {
			case "config":
				return // ядро складывает его само: schema и init
			case "actions":
				var scene rules.Scene
				_ = rules.Decode(c.Payload, &scene)
				got, err := b.Offered("dungeon_world", &scene)
				if err != nil {
					t.Fatal(err)
				}
				was, now = offersOf(plain(t, was)), offersOf(plain(t, got))
				for _, offers := range rules.Map(was) {
					for _, item := range rules.List(offers) {
						if offer := rules.Map(item); offer["key"] == "perform_move" { // прежде кнопка была по-английски
							offer["title"], offer["description"] = "Совершить ход", "Выбрать ход, бросить и решить, что изменилось"
						}
					}
				}
			case "report":
				var hero rules.Object
				_ = rules.Decode(c.Payload, &hero)
				got, err := b.Tell(rules.Summary{System: "dungeon_world", Characters: []rules.Object{hero}})
				if err != nil {
					t.Fatal(err)
				}
				now = plain(t, got)["characters"].([]any)[0]
			default:
				got, err := b.Card(rules.Card{System: "dungeon_world", Entity: c.Entity, Kind: c.Kind, Data: data, Tags: rules.IDs(c.Payload["tags"]), Context: c.Context})
				if err != nil {
					t.Fatal(err)
				}
				now = plain(t, got)
			}
			if c.Kind == "schema" && c.Entity == "character" {
				// Набор «16 16 13 12 9 8» терял вторую шестнадцать: харизме ничего не доставалось.
				dig(was, "constraints")["stat_arrays"] = dig(now, "constraints")["stat_arrays"]
			}
			if moves := dig(was, "pbta"); c.Kind == "schema" && moves != nil {
				// Ходы классов в прежнем справочнике стояли дважды.
				seen := map[any]bool{}
				moves["moves"] = slices.DeleteFunc(rules.List(moves["moves"]), func(m any) bool {
					id := rules.Map(m)["id"]
					again := seen[id]
					seen[id] = true
					return again
				})
			}
			if c.Kind == "validate" {
				a, b := rules.Map(was), rules.Map(now)
				if a["упал"] != nil {
					// На таких листах прежняя проверка падала вовсе.
					if b["ok"] == nil {
						t.Fatal("нет ответа")
					}
					return
				}
				sameCard(t, c, data, a, b)
				return
			}
			if d := diff("", was, now); len(d) > 0 {
				t.Errorf("%s", strings.Join(d[:min(len(d), 12)], "\n"))
			}
		})
	}
}

func offersOf(roles map[string]any) map[string]any {
	out := map[string]any{}
	for role, offers := range roles {
		keys := []any{}
		for _, offer := range rules.List(offers) {
			keys = append(keys, pick(rules.Map(offer), "key", "roles", "title", "description"))
		}
		out[role] = keys
	}
	return out
}

func sameCard(t *testing.T, c oldCard, sent, was, now map[string]any) {
	t.Helper()
	paths := func(answer map[string]any, level string) []string {
		out := []string{}
		for _, item := range rules.List(answer["issues"]) {
			issue := rules.Map(item)
			if (issue["icon"] == level) || issue["icon"] == nil && issue["level"] == level {
				out = append(out, strings.Join(strings.Split(rules.Text(issue["path"]), ".")[:2], "."))
			}
		}
		slices.Sort(out)
		return slices.Compact(out)
	}
	if was["ok"] != now["ok"] {
		t.Fatalf("ok: было %v, стало %v\n%v\n%v", was["ok"], now["ok"], was["issues"], now["issues"])
	}
	if c.Entity == "character" {
		for _, level := range []string{"error", "warning"} {
			if a, b := paths(was, level), paths(now, level); !slices.Equal(a, b) {
				t.Errorf("%s: было %v, стало %v", level, a, b)
			}
		}
	}
	before, after := dig(was, "result", "data"), dig(now, "result", "data")
	// Раненный до нуля после правки карточки вставал с полным здоровьем.
	if c.Entity == "character" && rules.Int(sent["hp"]) == 0 && rules.Int(sent["max_hp"]) > 0 && after["hp"] == 0. {
		before["hp"] = after["hp"]
	}
	if !reflect.DeepEqual(before, after) {
		t.Errorf("карточка:\n%s", strings.Join(diff("", before, after), "\n"))
	}
}

func saved(t *testing.T, entity string, data map[string]any) (map[string]any, []any) {
	t.Helper()
	got, err := book().Card(rules.Card{System: "dungeon_world", Entity: entity, Kind: "validate", Data: data})
	if err != nil {
		t.Fatal(err)
	}
	answer := plain(t, got)
	return dig(answer, "result", "data"), rules.List(answer["issues"])
}

func TestHeroCard(t *testing.T) {
	stats := map[string]any{"str": 17, "dex": 16, "con": 13, "int": 12, "wis": 9, "cha": 9}
	sheet := map[string]any{"playbook_id": "fighter", "level": 3, "stats": stats, "hp": 0, "max_hp": 23, "debilities": []any{"weak"},
		"state": map[string]any{"resources": []any{map[string]any{"spec_id": "forward", "amount": 1}}}}
	data, issues := saved(t, "character", sheet)
	for _, issue := range issues {
		if path := rules.Map(issue)["path"]; path == "data.stats" {
			t.Error("16 15 13 12 9 8 и два повышения — обычный набор")
		}
	}
	equal(t, "упавший до нуля", data["hp"], 0)
	equal(t, "сила с травмой", dig(data, "stat_modifiers")["str"], 1)
	if rules.Map(rules.List(dig(data, "state")["resources"])[0])["id"] == "" {
		t.Error("бонус без id не потратить")
	}
	sheet["max_hp"] = 0
	fresh, _ := saved(t, "character", sheet)
	equal(t, "новый персонаж здоров", fresh["hp"], fresh["max_hp"])
}

func TestReport(t *testing.T) {
	d := newDesk(t, "perform_move")
	toRoll(d, "go_aggro", "str")
	d.total = 2
	d.do("submit", player, map[string]any{"_stageKey": "perform_move.roll", "roll_seed": "рисунок"})
	d.send(gm, damage("a", "npc", orc, "3"), func() map[string]any {
		line := resource("f", "character", friend, 1)
		line["status"], line["label"] = "skipped", "forward ×1"
		return line
	}())
	d.throw("a", 0)
	d.finish()
	xp := newDesk(t, "grant_xp")
	xp.do("start", gm, nil)
	xp.do("submit", gm, map[string]any{"character_ids": []string{hero}, "amount": 2, "comment": "за [//npc:" + strings.Repeat("0", 8) + "-0000-0000-0000-000000000001]"})

	ask := rules.Summary{System: "dungeon_world", Names: rules.Names{"00000000-0000-0000-0000-000000000001": "Орка"}, Characters: []rules.Object{}}
	for _, done := range []*desk{d, xp} {
		var wf *rules.Workflow
		if err := rules.Decode(done.turn, &wf); err != nil {
			t.Fatal(err)
		}
		ask.Actions = append(ask.Actions, rules.Played{ActionKey: done.key, Workflow: wf})
	}
	told, err := book().Tell(ask)
	if err != nil {
		t.Fatal(err)
	}
	move, given := told.Actions[0], told.Actions[1]
	equal(t, "ход", move.Title, "Руби и кромсай")
	equal(t, "рисунки", move.Seeds, "[рисунок]")
	if len(move.Lines) != 1 || !strings.HasPrefix(move.Lines[0], "2d6: 1 + 1 = 5") || !strings.Contains(move.Lines[0], "провал") {
		t.Errorf("строки хода: %q", move.Lines)
	}
	equal(t, "опыт", strings.Join(given.Lines, " | "), "+2 опыта: Бран | за Орка")
}

// TestReportOfOldGames: у игр до переноса правил бросок лежит в стадии, а строку урона заявляли дважды.
func TestReportOfOldGames(t *testing.T) {
	orcID := "11111111-1111-1111-1111-111111111111"
	label := "Жук: Урон d8 → [//npc:" + orcID + "]"
	told, err := book().Tell(rules.Summary{
		System: "dungeon_world", Names: rules.Names{orcID: "Орк"}, Characters: []rules.Object{},
		Actions: []rules.Played{{ActionKey: "perform_move", Workflow: &rules.Workflow{StageData: map[string]any{
			"moves": []any{map[string]any{
				"id": "hack_and_slash", "title": "Руби и кромсай", "effect": "общий", "effect_10_plus": "На 10+: урон и уход.",
			}},
			"stages": map[string]any{
				"perform_move.declare": map[string]any{"move_id": "hack_and_slash", "move_ids": []any{"hack_and_slash"}},
				"perform_move.roll": map[string]any{
					"dice": []any{5, 6}, "total": 13, "outcome": "hit_10_plus", "expression": "2d6", "roll_seed": "s1",
				},
				"perform_move.change_manifest": map[string]any{"lines": []any{
					map[string]any{"label": label, "payload": map[string]any{}},
					map[string]any{"label": label, "payload": map[string]any{"dice": []any{6}, "total_raw": 6}},
				}},
			},
		}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	move := told.Actions[0]
	equal(t, "ход", move.Title, "Руби и кромсай")
	equal(t, "строки", strings.Join(move.Lines, " | "),
		"2d6: 5 + 6 = 13 — 10+, полный успех | На 10+: урон и уход. | Жук: Урон d8 → Орк: 6 = 6")
	equal(t, "рисунки", move.Seeds, "[s1]")
}
