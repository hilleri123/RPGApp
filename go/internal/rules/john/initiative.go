package john

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"rpg/internal/rules"
)

// Initiative — «Инициатива»: кто поставил больше жетонов, тот управляет Джоном. Ничью решает d20.
type Initiative struct{ rules.NoDraft }

const (
	betStage    = "initiative.bet"
	tieDraw     = "initiative.tie_canvas"
	tieDecision = "initiative.tie_roll"
	betResult   = "initiative.result"
)

type (
	betContext struct {
		SceneID string `json:"sceneId"`
		Order   []bet  `json:"order"`
		// Current — чья очередь бросать d20.
		Current int      `json:"currentIndex"`
		Rollers []roller `json:"rollers"`
		// Tied — кто поставил поровну больше всех. Один — значит, ничьей не было.
		Tied []string `json:"tieEntityIds"`
	}
	bet struct {
		Character string `json:"entityId"`
		Name      string `json:"name"`
		// User — кто ставит за голос. Пусто — мастер.
		User      string `json:"ownerUserId"`
		Available int    `json:"available_tokens"`
		Tokens    *int   `json:"spend_tokens"`
		Rolled    bool   `json:"tieRolled"`
		D20       *int   `json:"tieResult"`
		Seed      string `json:"canvas_seed"`
	}
	roller struct {
		User      string `json:"userId"`
		Character string `json:"entityId"`
		Name      string `json:"name"`
	}
)

func (Initiative) Key() string { return "grudge.roll_initiative" }

func (Initiative) Offer(scene *rules.Scene) (rules.Offer, bool) {
	return rules.Offer{
		Title: "Инициатива", MasterOnly: true, Description: "Ставки жетонов; при равенстве — тай-брейк d20",
	}, inCharge(scene) == ""
}

func (Initiative) Visible(t *rules.Turn) []string {
	var c betContext
	_ = t.LoadContext(&c)
	who := []string{t.Participants.GM}
	for _, r := range c.Rollers {
		who = append(who, r.User)
	}
	return rules.Uniq(who...)
}

func (Initiative) Start(t *rules.Turn) error {
	if err := t.OnlyGM("Разыграть инициативу"); err != nil {
		return err
	}
	if t.Character(inCharge(&t.Scene)) != nil {
		return rules.Refuse("scene.data", "Джоном уже управляют")
	}
	c := betContext{SceneID: t.Scene.ID}
	for i := range t.Scene.Characters {
		hero := &t.Scene.Characters[i]
		tokens := int(readVoice(hero).Tokens)
		if tokens <= 0 {
			continue
		}
		user := t.PlayerOf(hero.ID)
		c.Order = append(c.Order, bet{Character: hero.ID, Name: hero.Name, User: user, Available: tokens})
		if user != "" {
			c.Rollers = append(c.Rollers, roller{User: user, Character: hero.ID, Name: hero.Name})
		}
	}
	if len(c.Order) == 0 {
		return rules.Refuse("", "В сцене ни у кого нет жетонов")
	}
	c.Current = len(c.Order)
	t.Begin(betStage, c)
	return nil
}

func (Initiative) Submit(t *rules.Turn) error {
	var c betContext
	if err := t.LoadContext(&c); err != nil {
		return err
	}
	err := error(nil)
	switch t.Workflow.StageKey {
	case betStage:
		err = c.bet(t)
	case tieDraw:
		err = c.draw(t)
	case tieDecision:
		err = c.decide(t)
	case betResult:
		err = c.finish(t)
	default:
		err = rules.ErrStage
	}
	if err == nil {
		t.SaveContext(c)
	}
	return err
}

func (c *betContext) bet(t *rules.Turn) error {
	// У человека может быть несколько голосов: сначала тот, за который он ещё не ставил.
	mine := -1
	for i, b := range c.Order {
		if decides(t, b.User) && (mine < 0 || b.Tokens == nil && c.Order[mine].Tokens != nil) {
			mine = i
		}
	}
	if mine < 0 {
		return rules.Refuse("", "У вас нет голоса в этой сцене")
	}
	n, ok := rules.ParseInt(t.Input["spend_tokens"])
	if b := &c.Order[mine]; !ok || n < 0 || n > b.Available {
		return rules.Refuse("spend_tokens", "%s может поставить от 0 до %d", b.Name, b.Available)
	}
	c.Order[mine].Tokens = &n
	if slices.ContainsFunc(c.Order, func(b bet) bool { return b.Tokens == nil }) {
		return nil
	}

	top := 0
	for _, b := range c.Order {
		top = max(top, *b.Tokens)
	}
	for _, b := range c.Order {
		if *b.Tokens == top {
			c.Tied = append(c.Tied, b.Character)
		}
	}
	if t.Workflow.StageKey = betResult; len(c.Tied) > 1 {
		t.Workflow.StageKey = tieDraw
		c.next()
	}
	return nil
}

// next передаёт очередь бросать следующему из тех, у кого ничья.
func (c *betContext) next() {
	c.Current = slices.IndexFunc(c.Order, func(b bet) bool { return !b.Rolled && slices.Contains(c.Tied, b.Character) })
	if c.Current < 0 {
		c.Current = len(c.Order)
	}
}

func (c *betContext) draw(t *rules.Turn) error {
	if c.Current >= len(c.Order) || !decides(t, c.Order[c.Current].User) {
		return rules.Refuse("", "Сейчас бросаете не вы")
	}
	seed := rules.Text(t.Input["canvas_seed"])
	if seed == "" {
		return rules.Refuse("canvas_seed", "Нарисуйте бросок")
	}
	b := &c.Order[c.Current]
	rolls, err := t.RollAll(rules.Ask{ID: "tie", Expression: "1d20", Seed: seed, Salt: b.Character})
	if err != nil {
		return err
	}
	roll := rolls["tie"]
	b.Seed, b.Rolled, b.D20 = seed, true, &roll.Total
	t.LogRoll(roll, rules.RollLog{
		Title: b.Name + ": ничья в ставках", Kind: tieDraw, Seed: seed, Total: roll.Total,
		Meta: map[string]any{"character_id": b.Character, "character_name": b.Name, "seed_hash": roll.SeedHash},
	})
	if c.next(); c.Current == len(c.Order) {
		t.Workflow.StageKey = tieDecision
	}
	return nil
}

func (c *betContext) decide(t *rules.Turn) error {
	if err := t.OnlyGM("Решить ничью"); err != nil {
		return err
	}
	switch rules.Text(t.Input["action"]) {
	case "reroll":
		for i := range c.Order {
			if b := &c.Order[i]; slices.Contains(c.Tied, b.Character) {
				b.Seed, b.Rolled, b.D20 = "", false, nil
			}
		}
		c.next()
		t.Workflow.StageKey = tieDraw
	case "confirm":
		if first, second := c.ranked()[0], c.ranked()[1]; *first.D20 == *second.D20 {
			return rules.Refuse("action", "На d20 снова поровну: нужен переброс")
		}
		t.Workflow.StageKey = betResult
	default:
		return rules.Refuse("action", "Подтвердите победителя или назначьте переброс")
	}
	return nil
}

// ranked — ставки от лучшей к худшей.
func (c *betContext) ranked() []bet {
	number := func(n *int) int {
		if n == nil {
			return 0
		}
		return *n
	}
	return slices.SortedStableFunc(slices.Values(c.Order), func(a, b bet) int {
		return cmp.Or(
			cmp.Compare(number(b.Tokens), number(a.Tokens)), cmp.Compare(number(b.D20), number(a.D20)), cmp.Compare(a.Character, b.Character),
		)
	})
}

func (c *betContext) finish(t *rules.Turn) error {
	if err := t.OnlyGM("Подвести итог ставок"); err != nil {
		return err
	}
	order := c.ranked()
	winner, buff := order[0], 0
	if len(order) > 1 {
		buff = *winner.Tokens - *order[1].Tokens
	}
	t.Set(rules.SceneKind, t.Scene.ID, winner.Character, "character_id")
	t.Set(rules.SceneKind, t.Scene.ID, buff, "buff")
	if hero := t.Character(winner.Character); hero != nil {
		t.Add(rules.Character, hero.ID, -min(*winner.Tokens, hero.Int("tokens")), "tokens")
	}
	t.Log(fmt.Sprintf("%s управляет Джоном, ставка %d", winner.Name, *winner.Tokens), "john")
	t.Finish(done)
	return nil
}

func (c *betContext) tell() *rules.Entry {
	order := c.ranked()
	entry := &rules.Entry{Title: "Джоном управляет " + order[0].Name}
	bets := []string{}
	for _, b := range order {
		if b.Tokens == nil {
			return nil
		}
		text := fmt.Sprintf("%s — %d", b.Name, *b.Tokens)
		if b.D20 != nil {
			text += fmt.Sprintf(", d20: %d", *b.D20)
		}
		bets = append(bets, text)
		entry.Seeds = append(entry.Seeds, rules.Uniq(b.Seed)...)
	}
	entry.Lines = []string{"Ставки: " + strings.Join(bets, "; ")}
	return entry
}
