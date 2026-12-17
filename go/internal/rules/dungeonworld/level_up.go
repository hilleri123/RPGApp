package dungeonworld

import (
	"cmp"
	"fmt"
	"slices"

	"rpg/internal/rules"
)

const (
	levelUpChoose = "level_up.choose"
	levelUpReview = "level_up.review"
	statMax       = 18
)

// LevelUp — «Повышение уровня»: игрок выбирает характеристику и ход, мастер подтверждает.
type LevelUp struct{}

type levelUpContext struct {
	SceneID string `json:"scene_id"`
	Entry   struct {
		Player    string  `json:"player_user_id"`
		Character string  `json:"character_id"`
		Name      string  `json:"character_name"`
		Level     int     `json:"level"`
		XP        int     `json:"xp"`
		Cost      int     `json:"xp_cost"`
		Stat      *string `json:"chosen_stat_id"`
		Move      *string `json:"chosen_move_id"`
		Custom    any     `json:"custom_move"`
		Comment   string  `json:"gm_comment"`
		Summary   string  `json:"summary"`
	} `json:"entry"`
}

// moveChoice — ход в списке выбора: сам ход, с какого он уровня и что нужно взять до него.
type moveChoice struct {
	Move
	Tier       string   `json:"tier"`
	TierBadge  string   `json:"tier_badge"`
	NeedIDs    []string `json:"requires_move_ids"`
	NeedTitles []string `json:"requires_move_titles"`
}

func (LevelUp) Key() string { return "level_up" }

// Visible: черновик видит только его игрок, проверку — ещё и мастер, итог — все.
func (LevelUp) Visible(t *rules.Turn) []string {
	var c levelUpContext
	_ = t.LoadContext(&c)
	switch {
	case t.Workflow.Status == rules.Completed:
		return nil
	case t.Workflow.StageKey == levelUpChoose:
		return rules.Uniq(c.Entry.Player)
	}
	return rules.Uniq(t.Participants.GM, c.Entry.Player)
}

func level(data map[string]any) int { return max(1, rules.Int(data["level"])) }

// levelCost — сколько опыта стоит следующий уровень.
func levelCost(data map[string]any) int { return level(data) + 7 }

func canLevelUp(data map[string]any) bool { return rules.Int(data["xp"]) >= levelCost(data) }

func (LevelUp) Start(t *rules.Turn) error {
	hero, player, stage := t.CharacterOf(t.Actor), t.Actor, levelUpChoose
	if id := rules.Text(t.Input["character_id"]); t.IsGM() && id != "" {
		// Мастер начинает за персонажа сразу с проверки: выберет и подтвердит сам.
		hero, player, stage = t.Character(id), cmp.Or(t.PlayerOf(id), t.Actor), levelUpReview
	}
	if hero == nil {
		return rules.Refuse("actor", "В этой сцене нет вашего персонажа")
	}

	var c levelUpContext
	e := &c.Entry
	c.SceneID, e.Player, e.Character, e.Name = t.Scene.ID, player, hero.ID, hero.Name
	e.Level, e.XP, e.Cost = level(hero.Data), hero.Int("xp"), levelCost(hero.Data)

	moves, growing, stats := movesToTake(hero.Data), false, []map[string]any{}
	for _, s := range skills {
		now := rules.Int(rules.Map(hero.Data["stats"])[s.ID])
		growing = growing || now < statMax
		stats = append(stats, map[string]any{
			"id": s.ID, "title": s.Title, "color": s.Color, "value": now, "can_increase": now < statMax,
		})
	}
	blockers := []string{}
	if !canLevelUp(hero.Data) {
		blockers = append(blockers, fmt.Sprintf("Недостаточно XP (нужно %d, есть %d)", e.Cost, e.XP))
	}
	if class := playbookID(hero.Data); len(moves) == 0 && class == "" {
		blockers = append(blockers, "У персонажа не выбран playbook")
	} else if len(moves) == 0 {
		blockers = append(blockers, "Нет доступных advanced-ходов для выбора")
	}
	if !growing {
		blockers = append(blockers, "Все характеристики уже на максимуме (18)")
	}

	t.Begin(stage, c)
	t.Stage("characterName", hero.Name)
	t.Stage("characterId", hero.ID)
	t.Stage("playbookId", playbookID(hero.Data))
	t.Stage("level", e.Level)
	t.Stage("xp", e.XP)
	t.Stage("xpCost", e.Cost)
	t.Stage("nextLevel", e.Level+1)
	t.Stage("stats", stats)
	t.Stage("moves", moves)
	t.Stage("skills", skills)
	t.Stage("canLevelUp", canLevelUp(hero.Data))
	t.Stage("blockers", blockers)
	t.Stage("awaitingGm", stage == levelUpReview)
	return nil
}

// movesToTake — ходы класса, которых у персонажа ещё нет. Старшие открываются с шестого уровня.
func movesToTake(data map[string]any) []moveChoice {
	out, class := []moveChoice{}, playbookOf(data)
	if class == nil {
		return out
	}
	owned := rules.IDs(data["moves"])
	add := func(ids []string, tier string) {
		for _, id := range ids {
			move := moveByID[id]
			if move == nil || slices.Contains(owned, id) || slices.ContainsFunc(out, func(m moveChoice) bool { return m.ID == id }) {
				continue
			}
			choice := moveChoice{Move: *move, Tier: tier, TierBadge: "ур. " + tier, NeedIDs: move.Condition.Moves}
			for _, need := range move.Condition.Moves {
				title := need
				if m := moveByID[need]; m != nil {
					title = cmp.Or(m.Title, need)
				}
				choice.NeedTitles = append(choice.NeedTitles, title)
			}
			out = append(out, choice)
		}
	}
	add(class.Advanced, "2+")
	if level(data)+1 >= 6 {
		add(class.AdvancedFrom6, "6+")
	}
	return out
}

func (LevelUp) Patch(t *rules.Turn) error {
	var c levelUpContext
	if err := t.LoadContext(&c); err != nil {
		return err
	}
	if t.Workflow.StageKey == levelUpChoose && t.Actor != c.Entry.Player {
		return rules.Refuse("", "Черновик меняет только игрок этого персонажа")
	}
	if t.Workflow.StageKey == levelUpReview && !t.IsGM() {
		return rules.Refuse("", "На проверке черновик меняет только мастер")
	}
	if value, ok := t.Input["stat_id"]; ok {
		c.Entry.Stat = optional(rules.Text(value))
	}
	if value, ok := t.Input["move_id"]; ok {
		c.Entry.Move = optional(rules.Text(value))
	}
	if value, ok := t.Input["custom_move"]; ok {
		c.Entry.Custom = nil
		if own := rules.Map(value); own != nil {
			c.Entry.Custom = own
		}
	}
	t.SaveContext(c)
	return nil
}

func optional(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func (LevelUp) Submit(t *rules.Turn) error {
	var c levelUpContext
	if err := t.LoadContext(&c); err != nil {
		return err
	}
	if t.Workflow.StageKey == levelUpChoose {
		return c.choose(t)
	}
	return c.review(t)
}

func (c *levelUpContext) choose(t *rules.Turn) error {
	e := &c.Entry
	if t.Actor != e.Player {
		return rules.Refuse("", "Черновик отправляет только игрок этого персонажа")
	}
	stat, move := rules.Text(t.Input["stat_id"]), rules.Text(t.Input["move_id"])
	if stat == "" || move == "" {
		return rules.Refuse("input", "Выберите характеристику и ход")
	}
	if _, err := c.ready(t); err != nil {
		return err
	}
	e.Stat, e.Move, e.Custom, e.Comment = &stat, &move, nil, ""
	e.Summary = fmt.Sprintf("%s: черновик — +1 %s, ход %s", cmp.Or(e.Name, "Персонаж"), stat, move)
	t.SaveContext(c)
	t.Stage("summary", e.Summary)
	t.Stage("stat_id", stat)
	t.Stage("move_id", move)
	t.Stage("awaitingGm", true)
	t.Workflow.StageKey = levelUpReview
	return nil
}

// ready — персонаж ещё в сцене и опыта хватает.
func (c *levelUpContext) ready(t *rules.Turn) (*rules.Object, error) {
	hero := t.Character(c.Entry.Character)
	if hero == nil {
		return nil, rules.Refuse("character", "Персонажа нет в этой сцене")
	}
	if !canLevelUp(hero.Data) {
		return nil, rules.Refuse("xp", "Не хватает опыта: нужно %d, есть %d", levelCost(hero.Data), hero.Int("xp"))
	}
	return hero, nil
}

func (c *levelUpContext) review(t *rules.Turn) error {
	e := &c.Entry
	if !t.IsGM() {
		return rules.Refuse("", "Повышение подтверждает или возвращает мастер")
	}
	decision := rules.Text(t.Input["decision"])
	e.Comment, _ = t.Input["comment"].(string)
	switch decision {
	case "reject":
		t.SaveContext(c)
		t.Stage("awaitingGm", false)
		t.Stage("gmComment", e.Comment)
		t.Workflow.StageKey = levelUpChoose
		return nil
	case "approve":
	default:
		return rules.Refuse("decision", "Подтвердите повышение или верните его игроку")
	}

	// Мастер может поправить выбор игрока или вписать свой ход.
	chosen := func(field string, draft *string) string {
		if s := rules.Text(t.Input[field]); s != "" || draft == nil {
			return s
		}
		return *draft
	}
	stat, move := chosen("stat_id", e.Stat), chosen("move_id", e.Move)
	raw := rules.Map(t.Input["custom_move"])
	if raw == nil {
		raw = rules.Map(e.Custom)
	}
	label := move
	var own *CustomMove
	if raw != nil {
		own = &CustomMove{}
		if err := rules.Decode(raw, own); err != nil || own.ID == "" {
			return rules.Refuse("custom_move", "Свой ход заполнен неверно")
		}
		if rules.Text(own.Title) == "" {
			return rules.Refuse("custom_move", "Назовите свой ход")
		}
		move, label = own.ID, own.Title
	}
	if stat == "" || move == "" {
		return rules.Refuse("choice", "Выберите характеристику и ход")
	}
	hero, err := c.ready(t)
	if err != nil {
		return err
	}
	if err := levelUp(t, hero, stat, move, own); err != nil {
		return err
	}

	e.Level, e.XP = level(hero.Data)+1, hero.Int("xp")-levelCost(hero.Data)
	e.Stat, e.Move, e.Custom = &stat, &move, nil
	e.Summary = fmt.Sprintf("%s → ур. %d: +1 %s, ход %s", cmp.Or(e.Name, "Персонаж"), e.Level, stat, label)
	if own != nil {
		e.Custom = own
	}
	t.SaveContext(c)
	t.Stage("summary", e.Summary)
	t.Stage("level", e.Level)
	t.Stage("xp", e.XP)
	t.Stage("stat_id", stat)
	t.Stage("move_id", move)
	t.Stage("custom", own != nil)
	t.Stage("awaitingGm", false)
	t.Finish("level_up.result")
	return nil
}

// levelUp меняет лист: +1 к характеристике, новый ход, уровень и опыт.
func levelUp(t *rules.Turn, hero *rules.Object, stat, move string, own *CustomMove) error {
	stats := rules.Map(hero.Data["stats"])
	raw, known := stats[stat]
	if !known {
		return rules.Refuse("choice", "Такой характеристики нет: %s", stat)
	}
	value := rules.Int(raw) + 1
	if value > statMax {
		return rules.Refuse("choice", "Характеристика уже на максимуме")
	}
	if own == nil && !slices.ContainsFunc(movesToTake(hero.Data), func(m moveChoice) bool { return m.ID == move }) {
		return rules.Refuse("choice", "Этот ход сейчас взять нельзя")
	}

	on := func(value any, path ...string) { t.Set(rules.Character, hero.ID, value, path...) }
	if own != nil {
		kept := []any{*own}
		for _, item := range slices.Backward(rules.List(hero.Data["custom_moves"])) {
			if old := rules.Map(item); old != nil && rules.Text(old["id"]) != own.ID {
				kept = slices.Insert(kept, 0, item)
			}
		}
		on(kept, "custom_moves")
	}
	if moves := rules.IDs(hero.Data["moves"]); !slices.Contains(moves, move) {
		on(append(moves, move), "moves")
	}
	on(value, "stats", stat)
	// Прибавки считаются заново, и травмы при этом остаются в силе.
	grown := map[string]any{}
	for id, v := range stats {
		grown[id] = v
	}
	grown[stat] = value
	on(modifiers(grown, rules.IDs(hero.Data["debilities"])), "stat_modifiers")
	t.Add(rules.Character, hero.ID, -levelCost(hero.Data), "xp")
	on(level(hero.Data)+1, "level")

	if stat == "con" {
		was, now := hero.Int("max_hp"), hero.Int("max_hp")+1
		if class := playbookOf(hero.Data); class != nil {
			now = class.BaseHP + value
		}
		gain := max(0, now-was)
		if was <= 0 {
			gain = 1
		}
		on(now, "max_hp")
		t.Add(rules.Character, hero.ID, gain, "hp")
	}
	return nil
}
