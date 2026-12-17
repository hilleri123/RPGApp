package dungeonworld

import (
	"cmp"
	"slices"
	"strings"

	"rpg/internal/rules"
)

const (
	initiativeRoll   = "initiative.roll"
	initiativeReview = "initiative.review"
)

// RollInitiative — «Инициатива»: каждый бросает 2d6 + ЛОВ. Игроки — за своих персонажей, мастер одним
// рисунком — за всех NPC. Потом мастер поправляет порядок и подтверждает его.
type RollInitiative struct{}

type initEntry struct {
	ID       string  `json:"entity_id"`
	Kind     string  `json:"kind"`
	Name     string  `json:"name"`
	Owner    *string `json:"owner_user_id"`
	Rolled   bool    `json:"rolled"`
	Modifier int     `json:"modifier"`
	Dice     []int   `json:"dice"`
	// Рисунок, от которого брошены кубы: хэш и файл.
	Seed      string  `json:"roll_seed"`
	SeedImage *string `json:"seed_image_ref"`
	Total     int     `json:"total"`
	// Manual — итог поправил мастер.
	Manual bool `json:"manual"`
}

type initContext struct {
	SceneID string      `json:"scene_id"`
	Entries []initEntry `json:"entries"`
	// CustomOrder — мастер расставил порядок руками, перебросы его не сбивают.
	CustomOrder bool   `json:"custom_order"`
	NPCSeed     string `json:"npc_seed"`
}

func (RollInitiative) Key() string { return "roll_initiative" }

// Visible: бросают мастер и игроки этой сцены, порядок правит один мастер, итог виден всем.
func (RollInitiative) Visible(t *rules.Turn) []string {
	if t.Workflow.Status != rules.Active {
		return nil
	}
	ids := []string{t.Participants.GM}
	if t.Workflow.StageKey == initiativeRoll {
		var c initContext
		_ = t.LoadContext(&c)
		for _, e := range c.Entries {
			ids = append(ids, e.owner())
		}
	}
	return rules.Uniq(ids...)
}

func (e initEntry) owner() string {
	if e.Owner == nil {
		return ""
	}
	return *e.Owner
}

func (RollInitiative) Start(t *rules.Turn) error {
	if !t.IsGM() {
		return rules.Refuse("", "Инициативу бросает только мастер")
	}
	if !queueAllowed(&t.Scene) {
		return rules.Refuse("", noQueueHere)
	}
	c := initContext{SceneID: t.Scene.ID, Entries: everyone(t)}
	if len(c.Entries) == 0 {
		return rules.Refuse("", "В сцене нет персонажей и NPC")
	}
	t.Begin(initiativeRoll, c)
	c.save(t)
	return nil
}

// everyone — все, кто может встать в очередь, ещё без бросков.
func everyone(t *rules.Turn) []initEntry {
	out := []initEntry{}
	for _, c := range t.Scene.Characters {
		e := initEntry{ID: c.ID, Kind: "character", Name: c.Name, Modifier: dexterity(c.Data)}
		if user := t.PlayerOf(c.ID); user != "" {
			e.Owner = &user
		}
		out = append(out, e)
	}
	for _, n := range t.Scene.NPCs {
		out = append(out, initEntry{ID: n.ID, Kind: "npc", Name: n.Name, Modifier: dexterity(n.Data)})
	}
	return out
}

// save кладёт память хода и список тех, кого ещё можно добавить в очередь.
func (c *initContext) save(t *rules.Turn) {
	t.SaveContext(c)
	left := []map[string]any{}
	for _, e := range everyone(t) {
		if c.find(e.ID) < 0 {
			left = append(left, map[string]any{"id": e.ID, "kind": e.Kind, "name": e.Name, "modifier": e.Modifier})
		}
	}
	t.Stage("candidates", left)
}

func (c *initContext) find(id string) int {
	return slices.IndexFunc(c.Entries, func(e initEntry) bool { return e.ID == id })
}

// roll бросает за указанных участников от одного рисунка: кубы у каждого свои.
func (c *initContext) roll(t *rules.Turn, seed string, who []int) error {
	asks := []rules.Ask{}
	for _, i := range who {
		asks = append(asks, rules.Ask{ID: c.Entries[i].ID, Seed: seed, Salt: c.Entries[i].ID, Expression: "2d6"})
	}
	rolls, err := t.RollAll(asks...)
	if err != nil {
		return err
	}
	for _, i := range who {
		e := &c.Entries[i]
		roll := rolls[e.ID]
		e.Rolled, e.Manual, e.Dice, e.Total = true, false, roll.Dice, roll.Total+e.Modifier
		e.Seed, e.SeedImage = roll.Gesture, roll.SeedImage
	}
	return nil
}

func (RollInitiative) Submit(t *rules.Turn) error {
	var c initContext
	if err := t.LoadContext(&c); err != nil {
		return err
	}
	if t.Workflow.StageKey == initiativeReview {
		return c.confirm(t)
	}

	var mine, masters, all []int
	for i, e := range c.Entries {
		if e.Rolled {
			continue
		}
		all = append(all, i)
		if e.Kind == "npc" || e.owner() == "" {
			masters = append(masters, i)
		} else if e.owner() == t.Actor {
			mine = append(mine, i)
		}
	}
	op := rules.Text(t.Input["op"])
	if op == "" {
		switch {
		case !t.IsGM():
			op = "roll"
		case len(masters) > 0:
			op = "roll_npcs"
		default:
			op = "proceed"
		}
	}
	var who []int
	switch op {
	case "roll":
		who = mine
	case "roll_npcs":
		who = masters
	case "proceed":
		who = all
	default:
		return rules.Refuse("", "Неизвестная операция: %s", op)
	}
	seed := gesture(t.Input["roll_seed"])
	if seed == "" && (op != "proceed" || len(all) > 0) {
		return rules.Refuse("", drawFirst)
	}
	switch {
	case op == "roll" && len(who) == 0:
		return rules.Refuse("", "Нечего бросать: у вас нет персонажа, который ещё не бросал")
	case op == "roll_npcs" && !t.IsGM():
		return rules.Refuse("", "За NPC бросает только мастер")
	case op == "roll_npcs" && len(who) == 0:
		return rules.Refuse("", "Все NPC уже бросили")
	case op == "proceed" && !t.IsGM():
		return rules.Refuse("", "Завершить броски может только мастер")
	}
	if err := c.roll(t, seed, who); err != nil {
		return err
	}
	if op != "roll" && len(masters) > 0 {
		c.NPCSeed = c.Entries[masters[0]].Seed
	}
	if len(who) < len(all) {
		t.SaveContext(c)
		return nil
	}
	// Бросили все: дальше порядок смотрит мастер.
	c.sort()
	c.save(t)
	t.Workflow.StageKey = initiativeReview
	return nil
}

const drawFirst = "Нарисуйте жест: каждый бросок идёт от seed рисования"

// gesture — рисунок броска. Слишком короткое рисунком быть не может.
func gesture(value any) string {
	if s, ok := value.(string); ok && len([]rune(s)) >= 64 {
		return s
	}
	return ""
}

// sort: по убыванию итога, при равенстве персонажи раньше NPC, дальше по имени.
func (c *initContext) sort() {
	rank := map[string]int{"npc": 1}
	slices.SortStableFunc(c.Entries, func(a, b initEntry) int {
		return cmp.Or(cmp.Compare(b.Total, a.Total), cmp.Compare(rank[a.Kind], rank[b.Kind]),
			cmp.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)), cmp.Compare(a.ID, b.ID))
	})
}

func (c *initContext) confirm(t *rules.Turn) error {
	if !t.IsGM() {
		return rules.Refuse("", "Подтвердить порядок может только мастер")
	}
	if len(c.Entries) == 0 {
		return rules.Refuse("", "Очередь пуста")
	}
	q, line := queue{Values: map[string]int{}, Round: 1}, []string{}
	for _, e := range c.Entries {
		q.Order = append(q.Order, e.ID)
		q.Values[e.ID] = e.Total
		line = append(line, cmp.Or(e.Name, e.ID))
	}
	q.save(t)
	t.Log("Инициатива: "+strings.Join(line, " → "), "initiative")
	t.Finish("completed")
	return nil
}

// Patch — правки мастера: убрать (remove), добавить (add), перебросить (reroll), задать итог (values)
// и порядок (order).
func (RollInitiative) Patch(t *rules.Turn) error {
	if t.Workflow.StageKey != initiativeReview {
		return rules.Refuse("", "Порядок можно править после бросков")
	}
	if !t.IsGM() {
		return rules.Refuse("", "Порядок правит только мастер")
	}
	var c initContext
	if err := t.LoadContext(&c); err != nil {
		return err
	}
	remove, add, reroll := rules.IDs(t.Input["remove"]), rules.IDs(t.Input["add"]), rules.IDs(t.Input["reroll"])
	seed := gesture(t.Input["roll_seed"])
	if len(add)+len(reroll) > 0 && seed == "" {
		return rules.Refuse("", drawFirst)
	}
	c.Entries = slices.DeleteFunc(c.Entries, func(e initEntry) bool { return slices.Contains(remove, e.ID) })

	here := initContext{Entries: everyone(t)}
	var roll []int
	for _, id := range add {
		if c.find(id) >= 0 {
			continue
		}
		i := here.find(id)
		if i < 0 {
			return rules.Refuse("", "Такого участника нет в сцене")
		}
		c.Entries = append(c.Entries, here.Entries[i])
		roll = append(roll, len(c.Entries)-1)
	}
	for _, id := range reroll {
		i := c.find(id)
		if i < 0 {
			return rules.Refuse("", "Такого участника нет в очереди")
		}
		// Прибавка — из сцены, если участник ещё в ней.
		if now := here.find(id); now >= 0 {
			c.Entries[i] = here.Entries[now]
		}
		if !slices.Contains(roll, i) {
			roll = append(roll, i)
		}
	}
	if err := c.roll(t, seed, roll); err != nil {
		return err
	}
	for id, raw := range rules.Map(t.Input["values"]) {
		i := c.find(id)
		if i < 0 {
			return rules.Refuse("", "Такого участника нет в очереди")
		}
		total, ok := rules.ParseInt(raw)
		if !ok {
			return rules.Refuse("", "Итог должен быть числом")
		}
		c.Entries[i].Total, c.Entries[i].Manual = total, true
	}
	if order := rules.IDs(t.Input["order"]); len(order) > 0 {
		c.CustomOrder = true
		sorted := []initEntry{}
		for _, id := range order {
			if i := c.find(id); i >= 0 {
				sorted = append(sorted, c.Entries[i])
			}
		}
		// Кого мастер не назвал, но и не убирал, — в хвост.
		for _, e := range c.Entries {
			if !slices.Contains(order, e.ID) {
				sorted = append(sorted, e)
			}
		}
		c.Entries = sorted
	} else if !c.CustomOrder {
		c.sort()
	}
	c.save(t)
	return nil
}
