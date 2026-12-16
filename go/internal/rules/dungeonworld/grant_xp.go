// Package dungeonworld — правила Dungeon World.
package dungeonworld

import "rpg/internal/rules"

// GrantXP — «Выдать опыт»: мастер отмечает, кому, сколько и за что.
type GrantXP struct{}

func (GrantXP) Key() string { return "grant_xp" }

// Visible: форму видит мастер, выданный опыт — все.
func (GrantXP) Visible(t *rules.Turn) []string {
	if t.Workflow.Status == rules.Completed {
		return nil
	}
	return []string{t.Participants.GM}
}

func (GrantXP) Start(t *rules.Turn) error {
	if !t.IsGM() {
		return rules.Refuse("", "Только мастер выдаёт опыт")
	}
	heroes := []map[string]any{}
	for _, hero := range t.Scene.Characters {
		heroes = append(heroes, map[string]any{"id": hero.ID, "name": hero.Name})
	}
	t.Begin("grant_xp.form", map[string]any{"scene_id": t.Scene.ID})
	t.Stage("characters", heroes)
	t.Stage("amount", 1)
	return nil
}

func (GrantXP) Patch(*rules.Turn) error { return nil }

func (GrantXP) Submit(t *rules.Turn) error {
	if !t.IsGM() {
		return rules.Refuse("", "Только мастер выдаёт опыт")
	}
	ids, amount, comment := rules.IDs(t.Input["character_ids"]), rules.Int(t.Input["amount"]), rules.Text(t.Input["comment"])
	if len(ids) == 0 {
		return rules.Refuse("", "Выберите персонажа")
	}
	if amount == 0 {
		return rules.Refuse("", "Укажите число опыта")
	}
	for _, id := range ids {
		if t.Character(id) == nil {
			return rules.Refuse("", "Персонаж не в этой сцене")
		}
		t.Add(rules.Character, id, amount, "xp")
		t.Chronicle(rules.Line{
			Kind: "plugin:dw:xp", Text: comment, SubjectKind: rules.Character, SubjectID: id,
			Payload: map[string]any{"amount": amount},
		})
	}
	t.Stage("amount", amount)
	t.Stage("comment", comment)
	t.Stage("character_ids", ids)
	t.Finish("grant_xp.done")
	t.CanClose = true
	return nil
}
