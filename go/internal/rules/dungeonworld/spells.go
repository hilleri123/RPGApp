package dungeonworld

import (
	"cmp"

	"rpg/internal/rules"
)

const cantrip = "фокус"

// spellEntry — заклинание на листе персонажа вместе с тем, что о нём сказано в книге.
// Заполненное на листе важнее книги.
type spellEntry struct {
	ID          string   `json:"id"`
	SpellID     string   `json:"spell_id"`
	Title       string   `json:"title"`
	Level       int      `json:"level"`
	School      string   `json:"school"`
	Description string   `json:"description"`
	Tags        []string `json:"tags"`
	Prepared    bool     `json:"prepared"`
	// Free — не входит в сумму уровней и всегда подготовлено.
	Free      bool `json:"free"`
	IsCantrip bool `json:"is_cantrip"`
}

// spellsOf — заклинания листа. Записи без id пропускаются.
func spellsOf(data map[string]any) []spellEntry {
	out := []spellEntry{}
	for _, item := range rules.List(rules.Map(data["spellcasting"])["spells"]) {
		raw := rules.Map(item)
		if rules.Text(raw["id"]) == "" {
			continue
		}
		out = append(out, readSpell(raw))
	}
	return out
}

func readSpell(raw map[string]any) spellEntry {
	e := spellEntry{
		ID: rules.Text(raw["id"]), SpellID: rules.Text(raw["spell_id"]), Title: rules.Text(raw["title"]),
		Level: rules.Int(raw["level"]), School: rules.Text(raw["school"]), Description: rules.Text(raw["description"]),
		Tags: texts(raw["tags"]), Prepared: rules.Bool(raw["prepared"]), Free: rules.Bool(raw["free"]),
	}
	if book := spellByID[e.SpellID]; book != nil {
		e.Title, e.School = cmp.Or(e.Title, book.Title), cmp.Or(e.School, book.School)
		e.Description = cmp.Or(e.Description, book.Description)
		if len(e.Tags) == 0 {
			e.Tags = book.Tags
		}
		if raw["level"] == nil {
			e.Level = book.Level
		}
	}
	e.Title = cmp.Or(e.Title, e.SpellID)
	e.IsCantrip = e.School == cantrip
	return e
}

// texts — непустые строки списка. Повторы остаются.
func texts(value any) []string {
	out := []string{}
	for _, item := range rules.List(value) {
		if s := rules.Text(item); s != "" {
			out = append(out, s)
		}
	}
	return out
}
