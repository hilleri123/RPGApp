package dungeonworld

import (
	"cmp"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"rpg/internal/rules"
)

// Карточки Dungeon World: что в них лежит и что проверяется при сохранении.

const statMin = 3

// statArrays — наборы характеристик, из которых собирают персонажа.
var statArrays = [][]int{{16, 15, 13, 12, 9, 8}, {17, 15, 13, 11, 9, 8}, {16, 16, 13, 12, 9, 8}, {17, 15, 12, 11, 10, 8}}

func sheets() map[string]rules.Sheet {
	book := map[string]any{
		"skills": skills, "moves": moveList, "playbooks": playbooks, "resource_specs": resources,
		"spells": spells, "spell_books": spellBooks, "nameGenerators": nameTables,
	}
	npc := map[string]any{"pbta": book, "nameGenerators": nameTables}
	maps.Copy(npc, npcTags)
	tags := map[string][]tagInfo{}
	for _, tag := range itemTags {
		tags[tag.Group] = append(tags[tag.Group], tag.tagInfo)
	}
	return map[string]rules.Sheet{
		"character": {
			Fields:  rules.Fields(map[string]any{"pbta": book, "constraints": map[string]any{"stat_min": statMin, "stat_max": statMax, "stat_arrays": statArrays}}),
			Blank:   rules.Fields(newHero()),
			Check:   checkHero,
			Options: moveOptions,
		},
		"npc":  {Fields: rules.Fields(npc), Blank: rules.Fields(newNPC()), Check: checkNPC},
		"item": {Fields: rules.Fields(map[string]any{"tags": tags, "pbta": book, "nameGenerators": nameTables}), Blank: rules.Fields(itemSheet{Weight: 1}), Check: checkItem},
		"scene": {
			Fields: rules.Fields(map[string]any{"constraints": map[string]any{}, "sceneModes": []string{"travel", "camp", "action"}, "nameGenerators": nameTables}),
			Blank:  rules.Fields(map[string]any{"mode": "action", "initiative": queueOf(&rules.Scene{})}),
			Check:  checkScene,
		},
		"wallet": {
			Fields: rules.Fields(map[string]any{"currencies": []any{map[string]any{"id": "coin", "title": "Монеты", "rate": 1}}}),
			Blank:  rules.Fields(map[string]any{"balances": map[string]any{}}),
		},
	}
}

// ── персонаж ────────────────────────────────────────────────────────────────

type (
	heroSheet struct {
		Playbook  string                  `json:"playbook_id"`
		Moves     []string                `json:"moves"`
		Custom    []CustomMove            `json:"custom_moves"`
		Stats     map[string]rules.Number `json:"stats"`
		Modifiers map[string]int          `json:"stat_modifiers"`
		State     struct {
			Temporary []resource `json:"temp_bonuses"`
			Hold      []resource `json:"hold"`
			Resources []resource `json:"resources"`
		} `json:"state"`
		Spellcasting struct {
			Spells []sheetSpell `json:"spells"`
		} `json:"spellcasting"`
		Overrides  map[string]moveTexts `json:"move_overrides"`
		Race       string               `json:"race_id"`
		Alignment  string               `json:"alignment_id"`
		Notes      string               `json:"alignment_notes"`
		HP         rules.Number         `json:"hp"`
		MaxHP      rules.Number         `json:"max_hp"`
		Debilities []string             `json:"debilities"`
		Level      rules.Number         `json:"level"`
		XP         rules.Number         `json:"xp"`
		Armor      rules.Number         `json:"armor_cache"`
	}
	// resource — forward, ongoing и прочее, что копится на листе.
	resource struct {
		ID          string       `json:"id"`
		SpecID      string       `json:"spec_id"`
		Amount      rules.Number `json:"amount"`
		From        *string      `json:"source_move_id"`
		Description *string      `json:"description"`
	}
	sheetSpell struct {
		ID          string       `json:"id"`
		SpellID     string       `json:"spell_id"`
		Title       string       `json:"title"`
		Level       rules.Number `json:"level"`
		Prepared    bool         `json:"prepared"`
		Amount      rules.Number `json:"amount"`
		Source      string       `json:"source"`
		Notes       string       `json:"notes"`
		School      string       `json:"school"`
		Tags        []string     `json:"tags"`
		Description string       `json:"description"`
		Free        bool         `json:"free"`
	}
	// moveTexts — тексты хода, переписанные для одного персонажа.
	moveTexts struct {
		Title    string `json:"title"`
		Summary  string `json:"summary"`
		Trigger  string `json:"trigger"`
		Effect   string `json:"effect"`
		Effect10 string `json:"effect_10_plus"`
		Effect7  string `json:"effect_7_9"`
		Effect6  string `json:"effect_6_minus"`
	}
)

func (s *sheetSpell) UnmarshalJSON(raw []byte) error {
	type plain sheetSpell
	v := plain{Amount: 1, Source: "codex"}
	err := json.Unmarshal(raw, &v)
	*s = sheetSpell(v)
	return err
}

func newHero() *heroSheet {
	h := &heroSheet{Level: 1, Stats: map[string]rules.Number{}, Modifiers: map[string]int{}, Overrides: map[string]moveTexts{}}
	for _, s := range skills {
		h.Stats[s.ID] = 10
	}
	return h
}

func checkHero(c *rules.Check) any {
	h := newHero()
	h.Stats = map[string]rules.Number{}
	if c.Read(h) {
		for _, move := range h.Custom {
			if move.ID == "" || move.Title == "" {
				c.Error("custom_moves", "У своего хода должно быть название")
			}
		}
	}
	if c.Failed() {
		return c.Data // как прислали: сохранение через силу не должно стереть лист
	}
	h.tidy()
	h.checkStats(c)
	class := playbookByID[h.Playbook]
	h.checkMoves(c, class)
	for _, field := range []struct {
		path, title string
		value       rules.Number
		least       rules.Number
	}{{"hp", "Здоровье", h.HP, 0}, {"max_hp", "Максимум здоровья", h.MaxHP, 0}, {"level", "Уровень", h.Level, 1}, {"xp", "Опыт", h.XP, 0}, {"armor_cache", "Броня", h.Armor, 0}} {
		if field.value < field.least {
			c.Error(field.path, "%s: не меньше %d", field.title, field.least)
		}
	}
	if class != nil {
		h.checkOrigin(c, class)
		h.count(class)
	}
	stats := map[string]any{}
	for id, value := range h.Stats {
		stats[id] = int(value)
	}
	h.Modifiers = modifiers(stats, h.Debilities)
	return h
}

// tidy приводит лист в порядок: без повторов травм, с id у каждого бонуса — без него бонус не потратить.
func (h *heroSheet) tidy() {
	named := h.Debilities
	h.Debilities = []string{}
	for _, id := range rules.Uniq(named...) {
		if slices.ContainsFunc(debilities, func(d struct{ ID, Stat, Title string }) bool { return d.ID == id }) {
			h.Debilities = append(h.Debilities, id)
		}
	}
	for _, list := range [][]resource{h.State.Temporary, h.State.Hold, h.State.Resources} {
		for i := range list {
			list[i].ID = cmp.Or(list[i].ID, rand.Text())
		}
	}
	for i := range h.Spellcasting.Spells {
		s := &h.Spellcasting.Spells[i]
		s.Prepared = s.Prepared || s.Free
	}
}

// count — то, что следует из класса и характеристик.
func (h *heroSheet) count(class *Playbook) {
	constitution, ok := h.Stats["con"]
	if !ok {
		constitution = 10
	}
	fresh := h.HP == 0 && h.MaxHP == 0
	h.MaxHP = rules.Number(class.BaseHP) + constitution
	if fresh {
		h.HP = h.MaxHP // только что созданный; раненный до нуля так и лежит с нулём
	}
	for _, race := range class.Races {
		if race.ID == h.Race && !slices.Contains(h.Moves, race.MoveID) {
			h.Moves = append(h.Moves, race.MoveID)
		}
	}
}

func (h *heroSheet) checkStats(c *rules.Check) {
	whole := true
	for _, id := range slices.Sorted(maps.Keys(h.Stats)) {
		if !slices.ContainsFunc(skills, func(s Skill) bool { return s.ID == id }) {
			c.Error("stats."+id, "Нет такой характеристики: «%s»", id)
		} else if value := h.Stats[id]; value < statMin || value > statMax {
			c.Error("stats."+id, "%s = %d, а бывает от %d до %d", strings.ToUpper(id), value, statMin, statMax)
			whole = false
		}
	}
	for _, s := range skills {
		if _, ok := h.Stats[s.ID]; !ok {
			c.Error("stats."+s.ID, "Не хватает характеристики «%s»", s.Title)
			whole = false
		}
	}
	if whole && !h.usualStats() {
		c.Warn("stats", "Характеристики не складываются ни из одного стандартного набора. Проверьте, что так и задумано")
	}
}

// usualStats: стандартный набор и по единице за каждый уровень после первого.
func (h *heroSheet) usualStats() bool {
	now := []int{}
	for _, s := range skills {
		now = append(now, int(h.Stats[s.ID]))
	}
	slices.SortFunc(now, func(a, b int) int { return b - a })
	return slices.ContainsFunc(statArrays, func(array []int) bool {
		raised := 0
		for i, value := range now {
			if value < array[i] {
				return false
			}
			raised += value - array[i]
		}
		return raised == max(0, int(h.Level)-1)
	})
}

// pool — ходы, которые класс может взять: начальные, на выбор, расовые, с 2-го и с 6-го уровня.
func (p *Playbook) pool() (first, later, master []string) {
	first = slices.Clone(p.Starting)
	for _, group := range p.Choices {
		first = append(first, group...)
	}
	for _, race := range p.Races {
		first = append(first, race.MoveID)
	}
	for _, move := range moveList {
		if move.Kind == "basic" {
			first = append(first, move.ID)
		}
	}
	return first, p.Advanced, p.AdvancedFrom6
}

func (h *heroSheet) checkMoves(c *rules.Check, class *Playbook) {
	own := map[string]bool{}
	for _, move := range h.Custom {
		own[move.ID] = true
	}
	for id := range h.Overrides {
		path := "move_overrides." + id
		switch {
		case !slices.Contains(h.Moves, id):
			c.Warn(path, "Переписан ход, которого у персонажа нет: «%s»", titleOf(id))
		case own[id]:
			c.Warn(path, "Текст своего хода правится в самом ходе")
		case moveByID[id] == nil:
			c.Error(path, "Нет такого хода: «%s»", id)
		}
	}
	if class == nil {
		if h.Playbook != "" {
			c.Error("playbook_id", "Нет такого класса: «%s»", h.Playbook)
		} else if len(h.Moves) > 0 {
			c.Warn("moves", "Ходы есть, а класс не выбран")
		}
		return
	}

	titles := func(ids []string) string {
		out := []string{}
		for _, id := range ids {
			out = append(out, titleOf(id))
		}
		return strings.Join(out, ", ")
	}
	among := func(list []string) []string {
		return slices.DeleteFunc(slices.Clone(h.Moves), func(id string) bool { return !slices.Contains(list, id) })
	}
	if missing := slices.DeleteFunc(slices.Clone(class.Starting), func(id string) bool { return slices.Contains(h.Moves, id) }); len(missing) > 0 {
		c.Warn("moves", "Не хватает начальных ходов класса: %s", titles(missing))
	}
	for _, group := range class.Choices {
		switch picked := among(group); {
		case len(picked) == 0:
			c.Warn("moves", "Выберите один начальный ход: %s", titles(group))
		case len(picked) > 1:
			c.Warn("moves", "Из этих начальных ходов берут один: %s", titles(picked))
		}
	}
	first, later, master := class.pool()
	for _, id := range h.Moves {
		switch {
		case own[id]:
		case moveByID[id] == nil:
			c.Error("moves", "Нет такого хода: «%s»", id)
		case !slices.Contains(slices.Concat(first, later, master), id):
			c.Warn("moves", "Ход «%s» не из класса «%s»", titleOf(id), class.Title)
		}
	}
	if len(among(later)) > 0 && h.Level < 2 {
		c.Warn("moves", "Продвинутые ходы берут со 2-го уровня")
	}
	if len(among(master)) > 0 && h.Level < 6 {
		c.Warn("moves", "Ходы 6–10 уровней берут с 6-го")
	}
}

func titleOf(move string) string {
	if known := moveByID[move]; known != nil {
		return known.Title
	}
	return move
}

func (h *heroSheet) checkOrigin(c *rules.Check, class *Playbook) {
	race := slices.ContainsFunc(class.Races, func(r Race) bool { return r.ID == h.Race })
	alignment := slices.ContainsFunc(class.Alignments, func(a Alignment) bool { return a.ID == h.Alignment })
	switch {
	case h.Race != "" && !race:
		c.Error("race_id", "У класса «%s» нет такой расы", class.Title)
	case h.Race == "" && len(class.Races) > 0:
		c.Warn("race_id", "Выберите расу")
	}
	switch {
	case h.Alignment != "" && !alignment:
		c.Error("alignment_id", "У класса «%s» нет такого мировоззрения", class.Title)
	case h.Alignment == "" && len(class.Alignments) > 0:
		c.Warn("alignment_id", "Выберите мировоззрение")
	}
}

// moveOptions — какие ходы показывать в карточке при этих классе и уровне.
func moveOptions(context map[string]any) any {
	data := rules.Map(context["data"])
	id := cmp.Or(rules.Text(context["playbook_id"]), playbookID(data))
	if id == "" {
		return map[string]any{}
	}
	class := playbookByID[id]
	if class == nil {
		return map[string]any{"playbook_id": id, "allowed_move_ids": []string{}}
	}
	level, ok := rules.ParseInt(context["level"])
	if !ok {
		level = max(1, rules.Int(data["level"]))
	}
	allowed, later, master := class.pool()
	if level >= 2 {
		allowed = append(allowed, later...)
	}
	if level >= 6 {
		allowed = append(allowed, master...)
	}
	allowed = rules.Uniq(allowed...)
	slices.Sort(allowed)
	return map[string]any{
		"playbook_id": id, "level": level, "allowed_move_ids": allowed,
		"starting_move_ids": class.Starting, "advanced_move_ids": class.Advanced, "advanced_move_ids_6_10": class.AdvancedFrom6,
	}
}

// ── NPC ─────────────────────────────────────────────────────────────────────

type npcSheet struct {
	HP      rules.Number `json:"hp"`
	Current rules.Number `json:"hp_current"`
	Armor   rules.Number `json:"armor"`
	Attacks []struct {
		Name   string   `json:"name"`
		Damage string   `json:"damage"`
		Range  []string `json:"range_tags"`
		Tags   []string `json:"attack_tags"`
	} `json:"attacks"`
	Instinct string `json:"instinct"`
	Moves    []struct {
		ID          string `json:"id"`
		Title       string `json:"title"`
		Description string `json:"description"`
		Hard        bool   `json:"is_hard"`
	} `json:"moves"`
	Group     []string `json:"group_tags"`
	Nature    []string `json:"nature_tags"`
	Qualities []string `json:"special_qualities"`
}

func newNPC() *npcSheet { return &npcSheet{HP: 6, Current: 6} }

func checkNPC(c *rules.Check) any {
	n := newNPC()
	if c.Read(n) {
		if n.HP < 1 {
			c.Error("hp", "Здоровья должно быть хотя бы 1")
		}
		if strings.TrimSpace(n.Instinct) == "" {
			c.Error("instinct", "Впишите инстинкт — чего хочет этот NPC")
		}
		for i, attack := range n.Attacks {
			path := fmt.Sprintf("attacks.%d.", i)
			if strings.TrimSpace(attack.Name) == "" {
				c.Error(path+"name", "Назовите атаку")
			}
			if strings.TrimSpace(attack.Damage) == "" {
				c.Error(path+"damage", "Укажите кубик урона атаки")
			}
			if len(attack.Range) == 0 {
				c.Error(path+"range_tags", "Укажите дальность атаки")
			}
		}
		for i, move := range n.Moves {
			if move.ID == "" || move.Title == "" {
				c.Error(fmt.Sprintf("moves.%d", i), "У хода NPC должно быть название")
			}
		}
	}
	if c.Failed() {
		return nil
	}
	n.Current = min(n.Current, n.HP)
	return n
}

// ── предмет ─────────────────────────────────────────────────────────────────

type (
	tagInfo struct {
		ID     string `json:"id"`
		Label  string `json:"label"`
		Hint   string `json:"hint"`
		Effect string `json:"effect"`
	}
	itemTag struct {
		tagInfo
		Group     string   `json:"group"`
		Mechanics mechanic `json:"mechanics"`
	}
	// mechanic — что тег меняет в правилах.
	mechanic struct {
		Dexterity    bool `json:"use_dex_for_melee"`
		Forceful     bool `json:"forceful"`
		IgnoresArmor bool `json:"ignores_armor"`
		Reload       bool `json:"requires_reload"`
		NoShield     bool `json:"no_shield"`
		Ongoing      int  `json:"ongoing_penalty"`
	}
	itemWeapon struct {
		Range     []string `json:"range_tags"`
		Mechanics []string `json:"mechanic_tags"`
		Dice      *string  `json:"damage_dice"`
		Bonus     *struct {
			Value rules.Number `json:"bonus"`
		} `json:"damage_bonus"`
		Piercing *valued `json:"piercing"`
		Ammo     *valued `json:"ammo"`
	}
	valued struct {
		Value rules.Number `json:"value"`
	}
	itemArmor struct {
		Armor *struct {
			Value  rules.Number `json:"value"`
			Stacks bool         `json:"stacks"`
		} `json:"armor"`
		Mechanics []string `json:"mechanic_tags"`
	}
	itemSheet struct {
		General []string       `json:"general_tags"`
		Weight  rules.Number   `json:"weight"`
		Cost    *rules.Number  `json:"cost"`
		Weapon  *itemWeapon    `json:"weapon"`
		Armor   *itemArmor     `json:"armor"`
		Derived map[string]any `json:"derived,omitempty"`
	}
)

func checkItem(c *rules.Check) any {
	item := itemSheet{Weight: 1}
	if !c.Read(&item) {
		return nil
	}
	known := func(path, group string, tags []string) {
		for _, id := range tags {
			if !slices.ContainsFunc(itemTags, func(t itemTag) bool { return t.ID == id && t.Group == group }) {
				c.Error(path, "Нет такого тега: «%s»", id)
			}
		}
	}
	derived := map[string]any{"weight": item.Weight}
	if w := item.Weapon; w != nil {
		known("weapon.range_tags", "range", w.Range)
		known("weapon.mechanic_tags", "weapon_mechanic", w.Mechanics)
		if len(w.Range) == 0 {
			c.Error("weapon.range_tags", "Укажите хотя бы один тег дальности")
		}
		does := mechanicsOf(w.Mechanics)
		if does.NoShield && item.Armor != nil && slices.Contains(item.Armor.Mechanics, "shield") {
			c.Error("weapon.mechanic_tags", "Двуручное оружие несовместимо со щитом")
		}
		counted := map[string]any{
			"damage_dice": w.Dice, "damage_bonus": 0, "piercing": 0, "use_dex": does.Dexterity, "forceful": does.Forceful,
			"ignores_armor": does.IgnoresArmor, "requires_reload": does.Reload, "range": w.Range,
		}
		if w.Bonus != nil {
			counted["damage_bonus"] = w.Bonus.Value
		}
		if w.Piercing != nil {
			counted["piercing"] = w.Piercing.Value
		}
		derived["weapon"] = counted
	}
	if a := item.Armor; a != nil {
		known("armor.mechanic_tags", "armor_mechanic", a.Mechanics)
		if slices.Contains(a.Mechanics, "clumsy") && !slices.Contains(a.Mechanics, "worn") {
			c.Error("armor.mechanic_tags", "Clumsy обычно сопровождает Worn")
		}
		if a.Armor == nil {
			c.Error("armor.armor", "Укажите значение брони")
		} else {
			derived["armor"] = map[string]any{
				"armor_value": a.Armor.Value, "stacks": a.Armor.Stacks,
				"ongoing_penalty": mechanicsOf(a.Mechanics).Ongoing, "is_shield": slices.Contains(a.Mechanics, "shield"),
			}
		}
	}
	if c.Failed() {
		return nil
	}
	for i, tag := range item.General {
		item.General[i] = strings.TrimSpace(tag)
	}
	item.General, item.Derived = rules.Uniq(item.General...), derived
	return item
}

// mechanicsOf складывает действие всех тегов.
func mechanicsOf(tags []string) (sum mechanic) {
	for _, t := range itemTags {
		if does := t.Mechanics; slices.Contains(tags, t.ID) {
			sum.Dexterity = sum.Dexterity || does.Dexterity
			sum.Forceful = sum.Forceful || does.Forceful
			sum.IgnoresArmor = sum.IgnoresArmor || does.IgnoresArmor
			sum.Reload = sum.Reload || does.Reload
			sum.NoShield = sum.NoShield || does.NoShield
			sum.Ongoing += does.Ongoing
		}
	}
	return sum
}

// ── сцена ───────────────────────────────────────────────────────────────────

func checkScene(c *rules.Check) any {
	scene := rules.Scene{Data: c.Data}
	q := queueOf(&scene)
	maps.DeleteFunc(q.Values, func(id string, _ int) bool { return !slices.Contains(q.Order, id) })
	return map[string]any{"mode": sceneMode(&scene), "initiative": q}
}
