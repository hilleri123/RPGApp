package rules_test

import (
	"encoding/json"
	"testing"

	"rpg/internal/rules"
)

// Перевод карточки на другие правила.
func convert(t *testing.T, system, entity, from, data string) map[string]any {
	t.Helper()
	var ask struct {
		System string          `json:"system"`
		Cards  []rules.Foreign `json:"cards"`
	}
	if err := json.Unmarshal([]byte(`{"system":"`+system+`","cards":[{"entity":"`+entity+`","from":"`+from+`","data":`+data+`}]}`), &ask); err != nil {
		t.Fatal(err)
	}
	got, err := book().Convert(ask)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(got[0])
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestConvertStartsBlankInAnotherFamily(t *testing.T) {
	orc := `{"hp":12,"hp_current":3,"armor":2,"instinct":"жечь"}`
	if got := convert(t, "gumshoe", "npc", "dungeon_world", orc); got["hp"] != nil || got["instinct"] != nil || got["skills"] == nil {
		t.Fatalf("от чужой игры в карточке ничего не остаётся: %v", got)
	}
	if got := convert(t, "dungeon_world", "npc", "gumshoe", `{"skills":{"health":4}}`); got["hp"] != 6.0 || got["skills"] != nil {
		t.Fatalf("новый NPC Dungeon World: %v", got)
	}
	// Своих полей у препятствия в Dungeon World нет: карточка пустая, но это объект, а не null.
	if got := convert(t, "dungeon_world", "obstacle", "gumshoe", `{"base_text":"Сейф"}`); got == nil || len(got) != 0 {
		t.Fatalf("препятствие Dungeon World: %v", got)
	}
}

func TestConvertKeepsCardsBetweenGumshoeGames(t *testing.T) {
	hero := `{"skills":{"health":8,"no_such":3},"initial_skills":{"health":8,"no_such":3},"points":{"investigativeMax":15,"generalMax":30},"tasks":[{"id":"t","description":"Дневник","bonus":2}]}`
	got := convert(t, "trail_of_cthulhu", "character", "gumshoe_with_tasks", hero)
	if skills := got["skills"].(map[string]any); skills["health"] != 8.0 || skills["no_such"] != nil {
		t.Fatalf("знакомый навык остаётся, незнакомый отпадает: %v", skills)
	}
	if got["tasks"] != nil {
		t.Fatalf("заданий в этой игре нет: %v", got)
	}
	clue := `{"base_text":"Сейф закрыт","investigative_skills":["no_such"],"spends":[{"id":"c1","name":"Шифр","cost":1,"info":"1-2-3"}]}`
	got = convert(t, "ezoterrorists", "obstacle", "gumshoe", clue)
	if got["base_text"] != "Сейф закрыт" || len(got["spends"].([]any)) != 1 || len(got["investigative_skills"].([]any)) != 0 {
		t.Fatalf("тексты улик переезжают: %v", got)
	}
	// Карточка, которую и без навыков не принять, начинается заново.
	if got := convert(t, "gumshoe", "item", "ezoterrorists", `{"weapon":{"type":"магия","damage":""}}`); got["weapon"] != nil {
		t.Fatalf("негодная карточка: %v", got)
	}
}
