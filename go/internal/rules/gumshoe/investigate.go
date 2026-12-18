package gumshoe

import (
	"slices"

	"rpg/internal/rules"
)

// Investigate — «Расследовать»: мастер назначает сыщика, тот покупает улики за очки навыков, мастер подтверждает.
type Investigate struct {
	rules.NoDraft
	skills *Skills
}

const (
	investigateAssign  = "gumshoe.investigate.assign"
	investigateSpend   = "gumshoe.investigate.spend_loop"
	investigateConfirm = "gumshoe.investigate.gm_confirm"
	investigateResult  = "gumshoe.investigate.result"
)

type (
	investigateContext struct {
		SceneID  string           `json:"sceneId"`
		Obstacle *seenObstacle    `json:"obstacle"`
		Entry    investigateEntry `json:"entry"`
	}
	investigateEntry struct {
		User      string   `json:"playerUserId"`
		Character string   `json:"characterId"`
		Obstacle  string   `json:"obstacle_id"`
		Bought    []bought `json:"spend_records"`
		Finished  bool     `json:"finished"`
	}
	// bought — улика, которую сыщик купил или просит. Что в ней, он узнаёт вместе с подтверждением.
	bought struct {
		Clue      string `json:"clue_spend_name"`
		Skill     string `json:"skill_name"`
		Cost      int    `json:"cost"`
		Info      string `json:"info"`
		Confirmed bool   `json:"confirmed"`
		Revealed  bool   `json:"revealed"`
	}
	// seenObstacle — препятствие глазами игрока: названия и цены улик, но не их содержание.
	seenObstacle struct {
		Name   string            `json:"name"`
		Skills []string          `json:"investigative_skills"`
		Titles map[string]string `json:"skill_titles"`
		Text   string            `json:"base_text"`
		Clues  []seenClue        `json:"spends"`
	}
	seenClue struct {
		Name string `json:"name"`
		Cost int    `json:"cost"`
	}
)

func (Investigate) Key() string { return "gumshoe.investigate_obstacle" }

func (Investigate) Visible(t *rules.Turn) []string {
	var c investigateContext
	_ = t.LoadContext(&c)
	switch {
	case t.Workflow.Status == rules.Completed:
		return rules.Uniq(t.Participants.GM, c.Entry.User)
	case t.Workflow.StageKey == investigateSpend:
		return rules.Uniq(c.Entry.User)
	}
	return []string{t.Participants.GM}
}

func (Investigate) Start(t *rules.Turn) error {
	if err := t.OnlyGM("Начать расследование"); err != nil {
		return err
	}
	if len(t.Scene.Obstacles) == 0 {
		return rules.Refuse("scene", "В этой сцене нечего расследовать")
	}
	t.Begin(investigateAssign, investigateContext{SceneID: t.Scene.ID})
	t.Workflow.Tags = []string{"hidden"}
	return nil
}

func (i Investigate) Submit(t *rules.Turn) error {
	var c investigateContext
	if err := t.LoadContext(&c); err != nil {
		return err
	}
	var err error
	switch t.Workflow.StageKey {
	case investigateAssign:
		err = i.assign(t, &c)
	case investigateSpend:
		err = i.buy(t, &c.Entry)
	case investigateConfirm:
		err = confirmClue(t, &c.Entry)
	case investigateResult:
		if err = t.OnlyGM("Закончить расследование"); err == nil {
			c.Entry.apply(t)
			t.Finish(done)
		}
	default:
		err = rules.ErrStage
	}
	if err == nil {
		t.SaveContext(c)
	}
	return err
}

func (i Investigate) assign(t *rules.Turn, c *investigateContext) error {
	if err := t.OnlyGM("Назначить расследование"); err != nil {
		return err
	}
	hero := t.Character(rules.Text(t.Input["character_id"]))
	if hero == nil {
		return rules.Refuse("character_id", "Выберите, кто расследует")
	}
	player := t.PlayerOf(hero.ID)
	if player == "" {
		return rules.Refuse("character_id", "За персонажа %s никто не играет", hero.Name)
	}
	subject := t.Obstacle(rules.Text(t.Input["obstacle_id"]))
	if subject == nil {
		return rules.Refuse("obstacle_id", "Выберите, что расследовать")
	}
	sheet, err := readObstacle(subject)
	if err != nil {
		return err
	}
	seen := seenObstacle{Name: subject.Name, Skills: sheet.Skills, Text: sheet.Text, Titles: map[string]string{}}
	for _, id := range sheet.Skills {
		seen.Titles[id] = i.skills.title(id)
	}
	for _, found := range sheet.Clues {
		seen.Clues = append(seen.Clues, seenClue{Name: found.name(), Cost: found.cost()})
	}
	c.Obstacle = &seen
	c.Entry = investigateEntry{User: player, Character: hero.ID, Obstacle: subject.ID}
	t.Workflow.StageKey = investigateSpend
	return nil
}

func readObstacle(subject *rules.Object) (sheet obstacleSheet, err error) {
	if rules.Decode(subject.Data, &sheet) != nil {
		return sheet, rules.Refuse("obstacle_id", "Карточка «%s» заполнена с ошибкой, сохраните её заново", subject.Name)
	}
	return sheet, nil
}

func (i Investigate) buy(t *rules.Turn, e *investigateEntry) error {
	if t.Actor != e.User {
		return rules.Refuse("", "Сейчас решает сыщик")
	}
	switch rules.Text(t.Input["action"]) {
	case "finish":
		e.Finished = true
		t.Workflow.StageKey = investigateResult
		return nil
	case "request_spend":
	default:
		return rules.Refuse("action", "Выберите улику или закончите расследование")
	}

	// Улику берём из сцены: в памяти хода её содержания нет, его увидел бы игрок.
	subject := t.Obstacle(e.Obstacle)
	if subject == nil {
		return rules.Refuse("", "Препятствия больше нет в этой сцене")
	}
	sheet, err := readObstacle(subject)
	if err != nil {
		return err
	}
	name := rules.Text(t.Input["clue_spend_name"])
	at := slices.IndexFunc(sheet.Clues, func(c clue) bool { return rules.Text(c.name()) == name })
	if name == "" || at < 0 {
		return rules.Refuse("clue_spend_name", "Такой улики здесь нет")
	}
	wanted := sheet.Clues[at]
	if slices.ContainsFunc(e.Bought, func(b bought) bool { return b.Clue == wanted.name() }) {
		return rules.Refuse("clue_spend_name", "Эта улика уже куплена")
	}
	skill := rules.Text(t.Input["skill_name"])
	if !slices.Contains(sheet.Skills, skill) {
		return rules.Refuse("skill_name", "Этот навык здесь не поможет")
	}
	have := points(t.Character(e.Character), skill)
	for _, b := range e.Bought {
		if b.Skill == skill {
			have -= b.Cost
		}
	}
	if have < wanted.cost() {
		return rules.Refuse("skill_name", "%s: осталось %d, а улика стоит %d", i.skills.title(skill), max(0, have), wanted.cost())
	}
	e.Bought = append(slices.Clone(e.Bought), bought{Clue: wanted.name(), Skill: skill, Cost: wanted.cost(), Info: wanted.Info})
	t.Workflow.StageKey = investigateConfirm
	return nil
}

func confirmClue(t *rules.Turn, e *investigateEntry) error {
	if err := t.OnlyGM("Подтвердить улику"); err != nil {
		return err
	}
	last := len(e.Bought) - 1
	if last < 0 || e.Bought[last].Confirmed {
		return rules.Refuse("", "Подтверждать нечего")
	}
	e.Bought = slices.Clone(e.Bought)
	switch rules.Text(t.Input["decision"]) {
	case "approve":
		e.Bought[last].Confirmed, e.Bought[last].Revealed = true, true
	case "reject":
		e.Bought = e.Bought[:last]
	default:
		return errDecision
	}
	t.Workflow.StageKey = investigateSpend
	return nil
}

var errDecision = rules.Refuse("decision", "Выберите: подтвердить или отклонить")

// apply тратит очки и отмечает в препятствии, кто купил улику.
func (e *investigateEntry) apply(t *rules.Turn) {
	hero := t.Character(e.Character)
	names := []string{}
	for _, b := range e.Bought {
		spend(t, rules.Character, hero, b.Skill, b.Cost)
		names = append(names, b.Clue)
	}
	subject := t.Obstacle(e.Obstacle)
	if subject == nil || len(names) == 0 {
		return
	}
	clues := rules.List(subject.Data["spends"])
	for _, item := range clues {
		if found := rules.Map(item); found != nil && slices.Contains(names, rules.Text(found["name"])) {
			found["purchased_by"] = rules.Uniq(append(rules.IDs(found["purchased_by"]), e.User)...)
		}
	}
	t.Set(rules.Obstacle, subject.ID, clues, "spends")
}
