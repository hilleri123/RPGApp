package john

import (
	"fmt"
	"slices"
	"strings"

	"rpg/internal/rules"
)

// Act — «Заявить действие»: голос, который управляет Джоном, бросает кубики. Хоть одна шестёрка — вышло.
type Act struct{ rules.NoDraft }

const (
	actDeclare = "john.action.declare"
	actReview  = "john.action.gm_review"
	actRoll    = "john.action.canvas"
	actResult  = "john.action.result"
	done       = "completed"

	plainDice, professionDice, tokenDice = 3, 4, 2
	mostDice                             = 100
)

type (
	actContext struct {
		SceneID string   `json:"sceneId"`
		Entry   actEntry `json:"entry"`
	}
	actEntry struct {
		// User — кто решает за голос. Пусто — мастер.
		User       string `json:"playerUserId"`
		Character  string `json:"characterId"`
		Name       string `json:"characterName"`
		Profession string `json:"profession"`
		Available  int    `json:"available_tokens"`

		Description    string `json:"description"`
		Tokens         *int   `json:"spend_tokens"`
		WithProfession bool   `json:"has_profession"`

		// Approved: nil — мастер ещё не решил или вернул заявку.
		Approved *bool  `json:"gm_approved"`
		Override *int   `json:"gm_dice_override"`
		Comment  string `json:"gm_comment"`

		Seed    string `json:"canvas_seed"`
		Count   *int   `json:"dice_count"`
		Dice    []int  `json:"dice_results"`
		Success *bool  `json:"success"`
	}
)

func (Act) Key() string { return "everyone_is_john.perform_action" }

func (Act) Offer(scene *rules.Scene) (rules.Offer, bool) {
	return rules.Offer{
		Title: "Заявить действие", MasterOnly: true, Description: "Игрок описывает действие, тратит жетоны и рисует бросок",
	}, inCharge(scene) != ""
}

func (Act) Visible(t *rules.Turn) []string {
	var c actContext
	_ = t.LoadContext(&c)
	player := c.Entry.User
	if player == "" {
		player = t.Participants.GM
	}
	switch t.Workflow.StageKey {
	case actDeclare, actRoll:
		return []string{player}
	case actReview:
		return []string{t.Participants.GM}
	}
	return rules.Uniq(t.Participants.GM, player)
}

func (Act) Start(t *rules.Turn) error {
	hero := t.Character(inCharge(&t.Scene))
	if hero == nil {
		return rules.Refuse("scene", "Сейчас Джоном никто не управляет. Сначала разыграйте инициативу")
	}
	user := t.PlayerOf(hero.ID)
	if !t.IsGM() && t.Actor != user {
		return rules.Refuse("", "Действие начинает мастер или тот, кто управляет Джоном")
	}
	v := readVoice(hero)
	t.Begin(actDeclare, actContext{SceneID: t.Scene.ID, Entry: actEntry{
		User: user, Character: hero.ID, Name: hero.Name, Profession: strings.TrimSpace(v.Profession), Available: int(v.Tokens),
	}})
	return nil
}

func (Act) Submit(t *rules.Turn) error {
	var c actContext
	if err := t.LoadContext(&c); err != nil {
		return err
	}
	e, err := &c.Entry, error(nil)
	switch t.Workflow.StageKey {
	case actDeclare:
		err = e.declare(t)
	case actReview:
		err = e.review(t)
	case actRoll:
		err = e.roll(t)
	case actResult:
		err = e.finish(t)
	default:
		err = rules.ErrStage
	}
	if err == nil {
		t.SaveContext(c)
	}
	return err
}

func (e *actEntry) declare(t *rules.Turn) error {
	if !decides(t, e.User) {
		return rules.Refuse("", "Заявляет тот, кто управляет Джоном")
	}
	tokens := rules.Int(t.Input["spend_tokens"])
	if tokens < 0 || tokens > e.Available {
		return rules.Refuse("spend_tokens", "Жетонов осталось %d", e.Available)
	}
	profession := rules.Bool(t.Input["has_profession"])
	if profession && e.Profession == "" {
		return rules.Refuse("has_profession", "У голоса нет профессии")
	}
	e.Description, e.Tokens, e.WithProfession = rules.Text(t.Input["description"]), &tokens, profession
	t.Workflow.StageKey = actReview
	return nil
}

func (e *actEntry) review(t *rules.Turn) error {
	if err := t.OnlyGM("Решить по заявке"); err != nil {
		return err
	}
	e.Comment, e.Override, e.Approved = rules.Text(t.Input["comment"]), nil, nil
	if n, ok := rules.ParseInt(t.Input["dice_override"]); ok {
		if n < 1 || n > mostDice {
			return rules.Refuse("dice_override", "Кубиков может быть от 1 до %d", mostDice)
		}
		e.Override = &n
	}
	yes, no := true, false
	switch rules.Text(t.Input["decision"]) {
	case "approve":
		e.Approved = &yes
		t.Workflow.StageKey = actRoll
	case "reject":
		e.Approved, e.Success = &no, &no
		t.Workflow.StageKey = actResult
	case "return":
		t.Workflow.StageKey = actDeclare
	default:
		return rules.Refuse("decision", "Одобрите заявку, верните или отклоните")
	}
	return nil
}

// dice — сколько кубиков бросать, если мастер не назначил своё число.
func (e *actEntry) dice() int {
	if e.Override != nil {
		return *e.Override
	}
	n := plainDice
	if e.WithProfession {
		n += professionDice
	}
	if e.Tokens != nil {
		n += tokenDice * *e.Tokens
	}
	return min(n, mostDice)
}

func (e *actEntry) roll(t *rules.Turn) error {
	if !decides(t, e.User) {
		return rules.Refuse("", "Бросает тот, кто управляет Джоном")
	}
	seed := rules.Text(t.Input["canvas_seed"])
	if seed == "" {
		return rules.Refuse("canvas_seed", "Нарисуйте бросок")
	}
	n := e.dice()
	roll, err := t.Roll("act", seed, fmt.Sprintf("%dd6", n))
	if err != nil {
		return err
	}
	success := slices.Contains(roll.Dice, 6)
	e.Seed, e.Count, e.Dice, e.Success = seed, &n, roll.Dice, &success
	t.Workflow.StageKey = actResult
	t.LogRoll(roll, rules.RollLog{
		Title: e.title(), Kind: actRoll, Seed: seed, Total: roll.Total, Outcome: e.outcome(),
		Meta: map[string]any{"character_id": e.Character, "character_name": e.Name, "seed_hash": roll.SeedHash},
	})
	return nil
}

func (e *actEntry) finish(t *rules.Turn) error {
	if err := t.OnlyGM("Подвести итог"); err != nil {
		return err
	}
	switch {
	case e.Approved != nil && !*e.Approved:
		// Мастер не принял заявку: броска не было, Джоном управляет тот же голос.
	case e.Success != nil && *e.Success:
		// Мастер мог поправить жетоны в карточке, пока шёл ход.
		if hero := t.Character(e.Character); hero != nil {
			t.Add(rules.Character, hero.ID, -min(*e.Tokens, hero.Int("tokens")), "tokens")
		}
	default:
		t.Set(rules.SceneKind, t.Scene.ID, nil, "character_id")
		t.Set(rules.SceneKind, t.Scene.ID, 0, "buff")
		t.Log(e.Name+" больше не управляет Джоном", "john")
	}
	t.Finish(done)
	return nil
}

func (e *actEntry) title() string {
	if e.Description == "" {
		return e.Name + ": действие Джона"
	}
	return e.Name + ": " + e.Description
}

func (e *actEntry) outcome() string {
	if e.Success != nil && *e.Success {
		return "успех"
	}
	return "провал"
}

func (e *actEntry) tell(names rules.Names) *rules.Entry {
	if len(e.Dice) == 0 {
		return nil
	}
	how := []string{}
	if e.WithProfession {
		how = append(how, "профессия «"+e.Profession+"»")
	}
	if e.Tokens != nil && *e.Tokens > 0 {
		how = append(how, fmt.Sprintf("жетонов поставлено %d", *e.Tokens))
	}
	line := fmt.Sprintf("%dк6: %s — %s", len(e.Dice), strings.Trim(strings.ReplaceAll(fmt.Sprint(e.Dice), " ", ", "), "[]"), e.outcome())
	if len(how) > 0 {
		line += " (" + strings.Join(how, ", ") + ")"
	}
	return &rules.Entry{Title: names.Clean(e.title()), Lines: []string{line}, Seeds: rules.Uniq(e.Seed)}
}
