package dungeonworld

import (
	"maps"
	"slices"

	"rpg/internal/rules"
)

const (
	prepareDraft  = "prepare_spells.draft"
	prepareReview = "prepare_spells.review"
)

// PrepareSpells — «Подготовить заклинания»: игрок отмечает, мастер подтверждает.
type PrepareSpells struct{}

type prepareContext struct {
	SceneID string `json:"scene_id"`
	Entry   struct {
		Player    string `json:"player_user_id"`
		Character string `json:"character_id"`
		Name      string `json:"character_name"`
		// Draft — отметки экрана: id, prepared, amount и всё, что он показывает рядом.
		Draft    []map[string]any `json:"prepared_draft"`
		Comment  string           `json:"comment"`
		Decision *string          `json:"decision"`
	} `json:"entry"`
}

func (PrepareSpells) Key() string { return "prepare_spells" }

func (PrepareSpells) Visible(t *rules.Turn) []string {
	var c prepareContext
	_ = t.LoadContext(&c)
	return rules.Uniq(t.Participants.GM, c.Entry.Player)
}

func (PrepareSpells) Start(t *rules.Turn) error {
	if sceneMode(&t.Scene) != "camp" {
		return rules.Refuse("scene", "Подготовить заклинания можно только в лагере")
	}
	hero, player := t.CharacterOf(t.Actor), t.Actor
	if id := rules.Text(t.Input["character_id"]); t.IsGM() && id != "" {
		hero, player = t.Character(id), t.PlayerOf(id)
	}
	if hero == nil || player == "" {
		return rules.Refuse("actor", "В этой сцене нет персонажа, который готовит заклинания")
	}

	class, owned := playbookID(hero.Data), 0
	var c prepareContext
	c.SceneID, c.Entry.Player, c.Entry.Character, c.Entry.Name = t.Scene.ID, player, hero.ID, hero.Name
	for _, s := range spellsOf(hero.Data) {
		if s.IsCantrip {
			owned++
		}
		c.Entry.Draft = append(c.Entry.Draft, map[string]any{
			"id": s.ID, "spell_id": s.SpellID, "prepared": s.Prepared || s.IsCantrip || s.Free, "amount": 1,
			"title": s.Title, "level": s.Level, "school": s.School, "description": s.Description, "tags": s.Tags,
			"is_cantrip": s.IsCantrip, "free": s.Free,
		})
	}
	inBook := 0
	for _, s := range spells {
		if s.School == cantrip && slices.Contains(s.Classes, class) {
			inBook++
		}
	}
	note := "Фокусы готовятся при каждой подготовке и не входят в сумму уровней."
	for _, book := range spellBooks {
		if book.ClassID == class && book.CantripNote != "" {
			note = book.CantripNote
		}
	}

	t.Begin(prepareDraft, c)
	t.Stage("spells", rules.List(rules.Map(hero.Data["spellcasting"])["spells"]))
	t.Stage("characterName", hero.Name)
	t.Stage("levelBudget", max(1, hero.Int("level"))+1)
	t.Stage("playbookId", class)
	t.Stage("cantripNote", note)
	t.Stage("cantripOwned", owned)
	t.Stage("cantripInCodex", inBook)
	return nil
}

func (PrepareSpells) Patch(t *rules.Turn) error {
	var c prepareContext
	if err := t.LoadContext(&c); err != nil {
		return err
	}
	if t.Actor != c.Entry.Player && !t.IsGM() {
		return rules.Refuse("", "Черновик меняет игрок этого персонажа или мастер")
	}
	c.read(t.Input)
	t.SaveContext(c)
	return nil
}

func (c *prepareContext) read(input map[string]any) {
	if input["prepared_draft"] == nil {
		return
	}
	c.Entry.Draft = []map[string]any{}
	for _, item := range rules.List(input["prepared_draft"]) {
		if row := rules.Map(item); row != nil {
			c.Entry.Draft = append(c.Entry.Draft, row)
		}
	}
}

func (PrepareSpells) Submit(t *rules.Turn) error {
	var c prepareContext
	if err := t.LoadContext(&c); err != nil {
		return err
	}
	if t.Workflow.StageKey == prepareDraft {
		if t.Actor != c.Entry.Player && !t.IsGM() {
			return rules.Refuse("", "Черновик меняет игрок этого персонажа или мастер")
		}
		c.Entry.Draft = nil
		c.read(t.Input)
		c.Entry.Decision, c.Entry.Comment = nil, ""
		t.SaveContext(c)
		t.Workflow.StageKey = prepareReview
		return nil
	}

	if !t.IsGM() {
		return rules.Refuse("", "Подготовку подтверждает мастер")
	}
	decision, comment := rules.Text(t.Input["decision"]), rules.Text(t.Input["comment"])
	if decision != "approve" && decision != "reject" {
		return rules.Refuse("decision", "Подтвердите подготовку или верните её игроку")
	}
	c.read(t.Input)
	c.Entry.Decision, c.Entry.Comment = &decision, comment
	t.SaveContext(c)
	if decision == "reject" {
		t.Workflow.StageKey = prepareDraft
		return nil
	}
	if hero := t.Character(c.Entry.Character); hero != nil {
		t.Set(rules.Character, hero.ID, prepared(hero.Data, c.Entry.Draft), "spellcasting", "spells")
	}
	t.Finish("completed")
	return nil
}

// prepared — заклинания листа с новыми отметками.
func prepared(data map[string]any, draft []map[string]any) []map[string]any {
	marks := map[string]map[string]any{}
	for _, row := range draft {
		marks[rules.Text(row["id"])] = row
	}
	out := []map[string]any{}
	for _, item := range rules.List(rules.Map(data["spellcasting"])["spells"]) {
		spell := maps.Clone(rules.Map(item))
		if spell == nil {
			continue
		}
		if mark := marks[rules.Text(spell["id"])]; rules.Bool(spell["free"]) {
			spell["prepared"] = true
		} else if mark != nil {
			spell["prepared"] = rules.Bool(mark["prepared"])
			if mark["amount"] != nil {
				spell["amount"] = max(1, rules.Int(mark["amount"]))
			}
		}
		out = append(out, spell)
	}
	return out
}
