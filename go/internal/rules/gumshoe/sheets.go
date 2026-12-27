package gumshoe

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/google/uuid"

	"rpg/internal/rules"
)

func (g game) sheets(skills *Skills) map[string]rules.Sheet {
	book := rules.Fields(skills.config())
	enemy := map[string]int{}
	for _, skill := range skills.List {
		if skills.kind(skill.ID) == general {
			enemy[skill.ID] = 0
		}
	}
	print := printer{skills}
	sheets := map[string]rules.Sheet{
		"character": {
			Fields: book, Blank: rules.Fields(g.newHero()), HTML: print.hero,
			Check: func(c *rules.Check) any { return g.checkHero(c, skills) },
		},
		"npc": {
			Fields: book, HTML: print.npc,
			Blank: rules.Fields(map[string]any{
				"name": "", "description": "", "skills": enemy, "items": []any{},
				"health": nil, "stability": nil, "armor": nil, "hitThreshold": nil,
			}),
			Check: func(c *rules.Check) any { return checkNPC(c, skills) },
		},
		"item": {
			Fields: rules.Fields(map[string]any{"tags": []string{"weapon", "armor", "consumable", "misc"}}),
			Blank:  rules.Fields(itemSheet{}), Check: checkItem, HTML: print.item,
		},
		"obstacle": {
			Fields: book, HTML: print.obstacle,
			Blank: rules.Fields(map[string]any{
				"type": "clue", "name": "", "description": "", "investigative_skills": []string{}, "spend_cost": 0, "reward": "",
			}),
			Check: func(c *rules.Check) any { return checkObstacle(c, skills) },
		},
		"scene":  {Fields: rules.Fields(map[string]any{"constraints": map[string]any{}})},
		"wallet": rules.Wallet(),
	}
	for _, entity := range []string{"character", "npc", "item", "obstacle"} {
		sheet := sheets[entity]
		sheet.Adopt = adopt(skills, entity == "npc", sheet.Check)
		sheets[entity] = sheet
	}
	return sheets
}

// adopt — карточка другой разновидности GUMSHOE: поля у них общие, а навыки свои, и незнакомые
// отпадают. Что и после этого не проходит проверку, начнётся с чистого листа.
func adopt(skills *Skills, enemy bool, check func(*rules.Check) any) func(string, map[string]any) any {
	return func(from string, data map[string]any) any {
		if len(data) == 0 || !slices.ContainsFunc(games, func(g game) bool { return g.ID == from }) {
			return nil
		}
		data = maps.Clone(data)
		for _, field := range []string{"skills", "initial_skills", "bonus_skills"} {
			if known, ok := data[field].(map[string]any); ok {
				known = maps.Clone(known)
				maps.DeleteFunc(known, func(id string, _ any) bool {
					kind := skills.kind(id)
					return kind == "" || enemy && kind != general
				})
				data[field] = known
			}
		}
		if list, ok := data["investigative_skills"].([]any); ok {
			data["investigative_skills"] = slices.DeleteFunc(slices.Clone(list), func(id any) bool {
				name, _ := id.(string)
				return skills.kind(name) != investigative
			})
		}
		c := &rules.Check{Data: data}
		out := check(c)
		if c.Failed() {
			return nil
		}
		return out
	}
}

// ── персонаж ────────────────────────────────────────────────────────────────

type (
	levels    map[string]rules.Number
	heroSheet struct {
		HitDifficulty rules.Number `json:"hit_difficulty"`
		// Skills — сколько очков осталось, Initial — сколько вложено, Bonus — сколько подарили правила.
		Skills  levels `json:"skills"`
		Initial levels `json:"initial_skills"`
		Bonus   levels `json:"bonus_skills"`
		Points  struct {
			Investigative rules.Number `json:"investigativeMax"`
			General       rules.Number `json:"generalMax"`
		} `json:"points"`
		Injuries []injury  `json:"injuries"`
		Spent    *invested `json:"skill_points,omitempty"`
		*TaskList
	}
	// invested — сколько всего вложено в навыки.
	invested struct {
		Investigative int `json:"investigativeTotal"`
		General       int `json:"generalTotal"`
	}
	injury struct {
		Level rules.Number `json:"level"`
		Tags  []string     `json:"tags"`
		Text  *string      `json:"text"`
	}
	// TaskList — личные задания персонажа и то, что он за них уже получил.
	TaskList struct {
		Tasks   []Task  `json:"tasks"`
		Bonuses []Bonus `json:"bonuses"`
	}
	Task struct {
		ID          string       `json:"id"`
		Description string       `json:"description"`
		Bonus       rules.Number `json:"bonus"`
	}
	Bonus struct {
		TaskID      *string      `json:"task_id"`
		Description string       `json:"description"`
		Bonus       rules.Number `json:"bonus"`
		ConfirmedAt *string      `json:"confirmed_at"`
	}
)

const usualDifficulty = 4

func (g game) newHero() heroSheet {
	h := heroSheet{HitDifficulty: usualDifficulty, Skills: levels{}, Initial: levels{}, Bonus: levels{}}
	h.Points.Investigative, h.Points.General = rules.Number(g.Investigative), rules.Number(g.General)
	for skill, n := range g.Bonus {
		h.Bonus[skill] = rules.Number(n)
	}
	if g.Tasks {
		h.TaskList = &TaskList{}
	}
	return h
}

func (g game) checkHero(c *rules.Check, skills *Skills) any {
	h := heroSheet{HitDifficulty: usualDifficulty, Skills: levels{}, Initial: levels{}, Bonus: levels{}, TaskList: &TaskList{}}
	if !c.Read(&h) {
		return c.Data
	}
	if h.HitDifficulty < 0 {
		c.Error("hit_difficulty", "Сложность попадания не бывает меньше нуля")
	}
	if h.Points.Investigative < 0 || h.Points.General < 0 {
		c.Error("points", "Запас очков не бывает меньше нуля")
	}
	for i, wound := range h.Injuries {
		if wound.Text == nil {
			c.Error(fmt.Sprintf("injuries.%d.text", i), "Опишите рану")
		}
		if wound.Level < 0 {
			c.Error(fmt.Sprintf("injuries.%d.level", i), "Тяжесть раны не бывает меньше нуля")
		}
	}
	for _, part := range []*levels{&h.Skills, &h.Initial, &h.Bonus} {
		if *part == nil {
			*part = levels{}
		}
	}
	h.Skills.check(c, "skills", skills)
	h.Initial.check(c, "initial_skills", skills)

	h.Spent = &invested{}
	for id, n := range h.Initial {
		if kind := skills.kind(id); kind == investigative {
			h.Spent.Investigative += int(n)
		} else if kind != "" {
			h.Spent.General += int(n)
		}
	}
	if most := int(h.Points.Investigative); h.Spent.Investigative > most {
		c.Error("initial_skills", "Слишком много очков исследования: %d из %d", h.Spent.Investigative, most)
	}
	if most := int(h.Points.General); h.Spent.General > most {
		c.Error("initial_skills", "Слишком много очков общих навыков: %d из %d", h.Spent.General, most)
	}
	if c.Failed() {
		return c.Data
	}

	if !g.Tasks {
		h.TaskList = nil
	} else {
		for i := range h.Tasks {
			if h.Tasks[i].ID == "" {
				h.Tasks[i].ID = uuid.NewString()
			}
		}
	}
	if g.Derive != nil {
		g.Derive(&h)
	}
	return h
}

func (l levels) check(c *rules.Check, field string, skills *Skills) {
	for _, id := range sortedKeys(l) {
		if skills.kind(id) == "" {
			c.Error(field+"."+id, "Неизвестный навык")
		}
	}
}

// ezoterroristBonuses — всем по очку оккультизма и самообладания, а восемь очков в одном навыке дарят очко другого.
func ezoterroristBonuses(h *heroSheet) {
	h.Bonus = levels{"occult": 1, stability: 1}
	if h.Initial["first_aid"] >= 8 {
		h.Bonus["pathology"] = 1
	}
	if h.Initial["surveillance"] >= 8 {
		h.Bonus["electronic_surveillance"] = 1
	}
	h.HitDifficulty = usualDifficulty
	if h.Initial["athletics"] >= 8 {
		h.HitDifficulty++
	}
}

// ── NPC ─────────────────────────────────────────────────────────────────────

type (
	npcSheet struct {
		Items  []itemSheet   `json:"items"`
		Skills levels        `json:"skills"`
		Armor  *rules.Number `json:"armor"`
		// Threshold — сколько надо выбросить, чтобы попасть. Не задан — обычная сложность.
		Threshold *rules.Number `json:"hitThreshold"`
		Attacks   []npcAttack   `json:"attacks"`
	}
	npcAttack struct {
		Name   *string `json:"name"`
		Damage *string `json:"attack_dmg"`
		Skill  *string `json:"attack_skill"`
	}
)

func readNPC(c *rules.Check) (npcSheet, bool) {
	usual := rules.Number(usualDifficulty)
	n := npcSheet{Skills: levels{}, Threshold: &usual}
	ok := c.Read(&n)
	return n, ok
}

func checkNPC(c *rules.Check, skills *Skills) any {
	n, ok := readNPC(c)
	if !ok {
		return c.Data
	}
	if n.Armor != nil && *n.Armor < 0 {
		c.Error("armor", "Броня не бывает меньше нуля")
	}
	if n.Threshold != nil && *n.Threshold < 1 {
		c.Error("hitThreshold", "Порог попадания — не меньше единицы")
	}
	for i, a := range n.Attacks {
		if a.Name == nil || a.Damage == nil || a.Skill == nil {
			c.Error(fmt.Sprintf("attacks.%d", i), "Укажите имя, урон и навык атаки")
		} else if _, clear := rules.ParseFormula(*a.Damage); !clear {
			c.Warn(fmt.Sprintf("attacks.%d.attack_dmg", i), "Не понимаю урон «%s». Напишите, например, 1d6+1", *a.Damage)
		}
	}
	for i := range n.Items {
		n.Items[i].check(c, fmt.Sprintf("items.%d.", i))
	}
	if n.Skills == nil {
		n.Skills = levels{}
	}
	n.Skills.check(c, "skills", skills)
	for _, id := range sortedKeys(n.Skills) {
		if skills.kind(id) == investigative {
			c.Error("skills."+id, "У NPC бывают только общие навыки")
		}
	}
	if c.Failed() {
		return c.Data
	}
	return n
}

// ── предмет ─────────────────────────────────────────────────────────────────

type (
	itemSheet struct {
		Tags   []string `json:"tags"`
		Weapon *weapon  `json:"weapon"`
		Armor  *armor   `json:"armor"`
	}
	weapon struct {
		Type   string `json:"type"`
		Damage string `json:"damage"`
	}
	armor struct {
		Rating rules.Number `json:"rating"`
		// Against — от чего спасает: melee, ranged или all.
		Against []string `json:"vs"`
	}
)

const (
	melee  = "melee"
	ranged = "ranged"
	all    = "all"
)

func checkItem(c *rules.Check) any {
	var item itemSheet
	if !c.Read(&item) {
		return c.Data
	}
	item.check(c, "")
	if c.Failed() {
		return c.Data
	}
	return item
}

func (i *itemSheet) check(c *rules.Check, at string) {
	tags := []string{}
	for _, tag := range i.Tags {
		tags = append(tags, strings.TrimSpace(tag))
	}
	i.Tags = rules.Uniq(tags...)
	if w := i.Weapon; w != nil {
		if w.Type != melee && w.Type != ranged {
			c.Error(at+"weapon.type", "Выберите, ближний это бой или дальний")
		}
		if strings.TrimSpace(w.Damage) == "" {
			c.Error(at+"weapon.damage", "Укажите урон оружия")
		} else if _, clear := rules.ParseFormula(w.Damage); !clear {
			c.Warn(at+"weapon.damage", "Не понимаю урон «%s». Напишите, например, 1d6+1", w.Damage)
		}
	}
	if a := i.Armor; a != nil {
		if a.Against == nil {
			a.Against = []string{all}
		}
		if a.Rating < 0 {
			c.Error(at+"armor.rating", "Броня не бывает меньше нуля")
		}
		for _, kind := range a.Against {
			if !slices.Contains([]string{melee, ranged, all}, kind) {
				c.Error(at+"armor.vs", "Не знаю такой защиты: %s", kind)
			}
		}
		if slices.Contains(a.Against, all) && len(a.Against) > 1 {
			c.Error(at+"armor.vs", "«От всего» не сочетается с другими отметками")
		}
	}
}

// ── препятствие ─────────────────────────────────────────────────────────────

type (
	obstacleSheet struct {
		Skills []string `json:"investigative_skills"`
		// Text — что узнают просто потому, что навык есть. Clues — что узнают за очки.
		Text  string `json:"base_text"`
		Clues []clue `json:"spends"`
	}
	clue struct {
		ID          string        `json:"id"`
		Name        *string       `json:"name"`
		Cost        *rules.Number `json:"cost"`
		Info        string        `json:"info"`
		PurchasedBy []string      `json:"purchased_by"`
	}
)

func (c clue) name() string { return deref(c.Name) }

func (c clue) cost() int {
	if c.Cost == nil {
		return 1
	}
	return int(*c.Cost)
}

func checkObstacle(c *rules.Check, skills *Skills) any {
	var o obstacleSheet
	if !c.Read(&o) {
		return c.Data
	}
	for _, id := range o.Skills {
		switch skills.kind(id) {
		case "":
			c.Error("investigative_skills", "Неизвестный навык: %s", id)
		case general:
			c.Error("investigative_skills", "%s — не навык расследования", skills.title(id))
		}
	}
	for i := range o.Clues {
		found := &o.Clues[i]
		if found.Name == nil {
			c.Error(fmt.Sprintf("spends.%d.name", i), "Назовите улику")
		}
		cost := rules.Number(found.cost())
		if found.Cost = &cost; cost < 0 {
			c.Error(fmt.Sprintf("spends.%d.cost", i), "Цена улики не бывает меньше нуля")
		}
		if uuid.Validate(found.ID) != nil {
			found.ID = uuid.NewString()
		}
	}
	if c.Failed() {
		return c.Data
	}
	// Игроки узнают о препятствии, только когда мастер назначит расследование.
	c.Tags = rules.Uniq(append(slices.Clone(c.Tags), "hidden")...)
	return o
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func sortedKeys(l levels) []string {
	keys := make([]string, 0, len(l))
	for key := range l {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}
