// Package john — правила Everyone Is John: игроки — голоса в голове Джона и спорят, кто им управляет.
//
// Управляет тот, кто поставил больше жетонов, пока не провалит действие. Кто сейчас управляет,
// записано в самой сцене: character_id.
package john

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"rpg/internal/rules"
)

const longestProfession = 128

func System() rules.System {
	return rules.System{
		ID:      "everyone_is_john",
		Actions: []rules.Action{Initiative{}, Act{}},
		Sheets: map[string]rules.Sheet{
			"character": {
				Fields: rules.Fields(map[string]any{
					"initialData": voice{Tokens: 15},
					"constraints": map[string]any{"professionMinLen": 1, "professionMaxLen": longestProfession},
				}),
				Blank: rules.Fields(voice{Tokens: 15}),
				Check: checkVoice,
				HTML:  printVoice,
			},
			"scene": {
				Fields: rules.Fields(map[string]any{"initialData": mind{}, "constraints": map[string]any{}}),
				Blank:  rules.Fields(mind{}),
				Check:  checkMind,
			},
			"wallet": rules.Wallet(),
		},
		TellAction: tellAction, TellCharacter: tellVoice,
	}
}

type (
	// voice — голос: персонаж игрока.
	voice struct {
		Profession string       `json:"profession"`
		Tokens     rules.Number `json:"tokens"`
	}
	// mind — сцена: кто управляет Джоном и на сколько жетонов он перебил следующего.
	mind struct {
		Character *string      `json:"character_id"`
		Buff      rules.Number `json:"buff"`
	}
)

func checkVoice(c *rules.Check) any {
	var v voice
	if !c.Read(&v) {
		return c.Data
	}
	v.Profession = strings.TrimSpace(v.Profession)
	if v.Profession == "" {
		c.Error("profession", "Укажите профессию")
	} else if n := utf8.RuneCountInString(v.Profession); n > longestProfession {
		c.Error("profession", "Профессия слишком длинная: %d букв из %d", n, longestProfession)
	}
	if v.Tokens < 0 {
		c.Error("tokens", "Жетонов не бывает меньше нуля")
	}
	if c.Failed() {
		return c.Data
	}
	return v
}

func checkMind(c *rules.Check) any {
	var m mind
	if !c.Read(&m) {
		return c.Data
	}
	if m.Character != nil && strings.TrimSpace(*m.Character) == "" {
		m.Character = nil
	}
	return m
}

func readVoice(o *rules.Object) (v voice) {
	_ = rules.Decode(o.Data, &v)
	return v
}

// inCharge — id голоса, который управляет Джоном в этой сцене.
func inCharge(scene *rules.Scene) string { return rules.Text(scene.Data["character_id"]) }

// decides — человек решает за голос: сам игрок, а если голос ничей — мастер.
func decides(t *rules.Turn, owner string) bool { return t.Actor == owner || owner == "" && t.IsGM() }

// ── итоги игры и PDF ────────────────────────────────────────────────────────

func tellVoice(o rules.Object) []rules.Row {
	v := readVoice(&o)
	rows := []rules.Row{}
	if v.Profession != "" {
		rows = append(rows, rules.Row{"Профессия", v.Profession})
	}
	return append(rows, rules.Row{"Жетоны", fmt.Sprint(v.Tokens)})
}

func tellAction(p rules.Played) *rules.Entry {
	if p.Workflow.Status != rules.Completed {
		return nil
	}
	switch p.ActionKey {
	case Act{}.Key():
		var c actContext
		if rules.Decode(p.Workflow.Context, &c) == nil {
			return c.Entry.tell(p.Names)
		}
	case Initiative{}.Key():
		var c betContext
		if rules.Decode(p.Workflow.Context, &c) == nil && len(c.Order) > 0 {
			return c.tell()
		}
	}
	return nil
}
