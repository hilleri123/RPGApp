package dungeonworld

import (
	"embed"
	"encoding/json"
	"slices"
	"strings"

	"rpg/internal/rules"
)

// Книга правил: ходы, классы, заклинания, теги предметов и NPC. Правится прямо в JSON.
// Поле, которого в файле нет, — пустое.
//
//go:embed book/*.json
var files embed.FS

type (
	Skill struct {
		ID    string `json:"id"`
		Title string `json:"title"`
		Color string `json:"color"`
	}
	ResourceSpec struct {
		ID                string `json:"id"`
		Title             string `json:"title"`
		Kind              string `json:"kind"`
		MaxAmount         *int   `json:"max_amount"`
		ConsumeOn         string `json:"consume_on"`
		ExpiresAfterScene bool   `json:"expires_after_scene"`
		Description       string `json:"description"`
	}
	Condition struct {
		Resource  []string `json:"requires_resource"`
		Context   []string `json:"requires_context"`
		Moves     []string `json:"requires_moves"`
		Forbidden []string `json:"forbidden_context"`
	}
	// ResourceMod — что ход делает с ресурсами персонажа.
	ResourceMod struct {
		Kind        string   `json:"kind"`
		SpecID      string   `json:"spec_id"`
		Amount      int      `json:"amount"`
		OnTier      []string `json:"on_tier"`
		Target      string   `json:"target"`
		Stats       []string `json:"filter_stats"`
		Moves       []string `json:"filter_moves"`
		Tags        []string `json:"filter_tags"`
		Description string   `json:"description"`
	}
	// Grant — ресурс, который ход может выдать.
	Grant struct {
		SpecID      string        `json:"spec_id"`
		InlineSpec  *ResourceSpec `json:"inline_spec"`
		Amount      int           `json:"amount"`
		OnTier      []string      `json:"on_tier"`
		Target      string        `json:"target"`
		Stats       []string      `json:"filter_stats"`
		Moves       []string      `json:"filter_moves"`
		Tags        []string      `json:"filter_tags"`
		Description string        `json:"description"`
	}
	DamageMod struct {
		FlatBonus    int      `json:"flat_bonus"`
		ExtraDice    []string `json:"extra_dice"`
		AddTags      []string `json:"add_tags"`
		SetBaseDie   *string  `json:"set_base_die"`
		IgnoresArmor bool     `json:"ignores_armor"`
		Piercing     int      `json:"piercing"`
		OnTier       []string `json:"on_tier"`
		Target       string   `json:"target"`
		Description  string   `json:"description"`
	}
	Option struct {
		ID    string `json:"id"`
		Label string `json:"label"`
	}
	Placeholder struct {
		ID         string   `json:"id"`
		Label      string   `json:"label"`
		Kind       string   `json:"kind"`
		Required   bool     `json:"required"`
		Options    []Option `json:"options"`
		LevelDelta int      `json:"level_delta"`
	}
	Move struct {
		ID           string        `json:"id"`
		Title        string        `json:"title"`
		Kind         string        `json:"kind"`
		Tags         []string      `json:"tags"`
		Condition    Condition     `json:"condition"`
		Stats        []string      `json:"available_stats"`
		Summary      string        `json:"summary"`
		Trigger      string        `json:"trigger"`
		Effect       string        `json:"effect"`
		Effect10     string        `json:"effect_10_plus"`
		Effect7      string        `json:"effect_7_9"`
		Effect6      string        `json:"effect_6_minus"`
		ResourceMods []ResourceMod `json:"resource_mods"`
		Grants       []Grant       `json:"grant_resources"`
		DamageMods   []DamageMod   `json:"damage_mods"`
		Placeholders []Placeholder `json:"placeholders"`
		CastsSpell   bool          `json:"casts_spell"`
	}
	// CustomMove — ход, придуманный для одного персонажа.
	CustomMove struct {
		ID       string   `json:"id"`
		Title    string   `json:"title"`
		Stats    []string `json:"available_stats"`
		Tags     []string `json:"tags"`
		Summary  string   `json:"summary"`
		Trigger  string   `json:"trigger"`
		Effect   string   `json:"effect"`
		Effect10 string   `json:"effect_10_plus"`
		Effect7  string   `json:"effect_7_9"`
		Effect6  string   `json:"effect_6_minus"`
		Grants   []Grant  `json:"grant_resources"`
	}
	Race struct {
		ID     string `json:"id"`
		Title  string `json:"title"`
		MoveID string `json:"move_id"`
	}
	Alignment struct {
		ID      string `json:"id"`
		Title   string `json:"title"`
		Summary string `json:"summary"`
	}
	Playbook struct {
		ID            string      `json:"id"`
		Title         string      `json:"title"`
		Archetype     string      `json:"archetype"`
		Summary       string      `json:"summary"`
		BaseHP        int         `json:"base_hp"`
		DamageDie     string      `json:"damage_die"`
		BaseLoad      int         `json:"base_load"`
		Starting      []string    `json:"starting_moves"`
		Choices       [][]string  `json:"starting_move_choices"`
		Advanced      []string    `json:"advanced_moves"`
		AdvancedFrom6 []string    `json:"advanced_moves_6_10"`
		Races         []Race      `json:"races"`
		Alignments    []Alignment `json:"alignments"`
	}
	Spell struct {
		ID          string   `json:"id"`
		Title       string   `json:"title"`
		Level       int      `json:"level"`
		School      string   `json:"school"`
		Tags        []string `json:"tags"`
		Description string   `json:"description"`
		Classes     []string `json:"classes"`
	}
	SpellBook struct {
		ID          string `json:"id"`
		Title       string `json:"title"`
		ClassID     string `json:"class_id"`
		Levels      []int  `json:"levels"`
		Summary     string `json:"summary"`
		CantripNote string `json:"cantrip_note"`
	}
)

// Чего в файле нет, то по умолчанию. Здесь — всё, у чего умолчание не пустое.

func (r *ResourceMod) UnmarshalJSON(raw []byte) error {
	type plain ResourceMod
	v := plain{Kind: "add", Amount: 1, Target: "self"}
	err := json.Unmarshal(raw, &v)
	*r = ResourceMod(v)
	return err
}

func (g *Grant) UnmarshalJSON(raw []byte) error {
	type plain Grant
	v := plain{Amount: 1, Target: "self"}
	err := json.Unmarshal(raw, &v)
	*g = Grant(v)
	return err
}

func (d *DamageMod) UnmarshalJSON(raw []byte) error {
	type plain DamageMod
	v := plain{Target: "target"}
	err := json.Unmarshal(raw, &v)
	*d = DamageMod(v)
	return err
}

func (p *Placeholder) UnmarshalJSON(raw []byte) error {
	type plain Placeholder
	v := plain{Kind: "text", Required: true, LevelDelta: -1}
	err := json.Unmarshal(raw, &v)
	*p = Placeholder(v)
	return err
}

func (m *Move) UnmarshalJSON(raw []byte) error {
	type plain Move
	v := plain{Kind: "class"}
	err := json.Unmarshal(raw, &v)
	*m = Move(v)
	return err
}

func (p *Playbook) UnmarshalJSON(raw []byte) error {
	type plain Playbook
	v := plain{BaseHP: 4, DamageDie: "d6", BaseLoad: 10}
	err := json.Unmarshal(raw, &v)
	*p = Playbook(v)
	return err
}

var (
	skills     = read[[]Skill]("skills")
	resources  = read[[]ResourceSpec]("resources")
	moveList   = read[[]Move]("moves")
	playbooks  = read[[]Playbook]("playbooks")
	spells     = read[[]Spell]("spells")
	spellBooks = read[[]SpellBook]("spell_books")
	itemTags   = read[[]itemTag]("item_tags")
	npcTags    = read[map[string]any]("npc_tags")
	nameTables = read[map[string]any]("names")

	moveByID     = index(moveList, func(m Move) string { return m.ID })
	playbookByID = index(playbooks, func(p Playbook) string { return p.ID })
	spellByID    = index(spells, func(s Spell) string { return s.ID })
)

func read[T any](name string) (out T) {
	raw, err := files.ReadFile("book/" + name + ".json")
	if err == nil {
		err = json.Unmarshal(raw, &out)
	}
	if err != nil {
		panic("книга правил, " + name + ".json: " + err.Error())
	}
	return out
}

func index[T any](list []T, id func(T) string) map[string]*T {
	out := make(map[string]*T, len(list))
	for i := range list {
		out[id(list[i])] = &list[i]
	}
	return out
}

// playbookOf — класс персонажа. Не выбран — nil.
func playbookOf(data map[string]any) *Playbook {
	return playbookByID[playbookID(data)]
}

func playbookID(data map[string]any) string {
	if id := rules.Text(data["playbook_id"]); id != "" {
		return id
	}
	return rules.Text(data["playbook"])
}

// modifier — прибавка к броску от значения характеристики.
func modifier(stat int) int {
	for _, step := range [][2]int{{3, -3}, {5, -2}, {8, -1}, {12, 0}, {15, 1}, {17, 2}} {
		if stat <= step[0] {
			return step[1]
		}
	}
	return 3
}

// Шесть травм: каждая отнимает единицу у своей характеристики.
var debilities = []struct{ ID, Stat, Title string }{
	{"weak", "str", "Слабость"}, {"shaky", "dex", "Дрожь"}, {"sick", "con", "Болезнь"},
	{"stunned", "int", "Оглушение"}, {"confused", "wis", "Замешательство"}, {"scarred", "cha", "Шрам"},
}

// modifiers — прибавки всех характеристик с учётом травм.
func modifiers(stats map[string]any, wounds []string) map[string]int {
	out := map[string]int{}
	for id, value := range stats {
		out[id] = modifier(rules.Int(value))
	}
	for _, d := range debilities {
		if slices.Contains(wounds, d.ID) {
			out[d.Stat]--
		}
	}
	return out
}

// sceneMode — чем занята группа: action (бой, опасность), camp (привал), travel (путь).
func sceneMode(scene *rules.Scene) string {
	switch mode := strings.ToLower(rules.Text(scene.Data["mode"])); mode {
	case "camp", "travel":
		return mode
	case "rest":
		return "camp"
	}
	return "action"
}
