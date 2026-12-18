package blades

import (
	"fmt"
	"slices"
	"strings"

	"rpg/internal/rules"
)

// Deed — «Действие»: игрок выбирает, что делает, мастер — насколько это опасно и чего даст.
// Игрок добавляет кубики и бросает, а от последствий может отбиться ценой стресса.
type Deed struct{ rules.NoDraft }

const (
	stageChoose   = "choose_action"
	stagePosition = "gm_set_position_effect"
	stageMods     = "player_add_mods"
	stageHelp     = "assist_confirm"
	stageRoll     = "prerollconfirm"
	stageFallout  = "mitigate"
	stageResist   = "resist"
	stageWrap     = "wrap_up"
	done          = "completed"
)

var (
	positions = map[string]string{"controlled": "под контролем", "risky": "рискованно", "desperate": "отчаянно"}
	effects   = map[string]string{"limited": "ограниченный", "standard": "обычный", "great": "отличный"}
	outcomes  = map[string]string{"bad": "провал", "mixed": "успех с последствиями", "good": "успех", "crit": "критический успех"}
)

type (
	deedContext struct {
		Character string `json:"character_id"`
		Name      string `json:"character_name"`
		// User — кто решает за персонажа. Пусто — мастер.
		User     string `json:"player_user_id"`
		Action   string `json:"selectedAction"`
		Rating   int    `json:"base"`
		Item     string `json:"item_id"`
		Position string `json:"position"`
		Effect   string `json:"effect"`
		Hint     string `json:"consequence_hint"`

		Mods    mods           `json:"mods"`
		Roll    *deedRoll      `json:"roll"`
		Resist  *resistRoll    `json:"resist"`
		Stress  []stressEvent  `json:"stressEvents"`
		Broken  []traumaChoice `json:"traumas"`
		Summary string         `json:"summary"`
	}
	mods struct {
		Push       bool   `json:"push"`
		Bargain    bool   `json:"devils_bargain"`
		Help       bool   `json:"help"`
		Helper     string `json:"helper_character_id"`
		HelperName string `json:"helper_name"`
		HelperUser string `json:"helper_user_id"`
		Confirmed  bool   `json:"help_confirmed"`
		// Declined — кто отказался помочь.
		Declined string `json:"declined_by"`
	}
	deedRoll struct {
		Pool    int    `json:"pool"`
		Dice    []int  `json:"rolls"`
		Best    int    `json:"best"`
		Outcome string `json:"outcome"`
		Seed    string `json:"canvas_seed"`
	}
	resistRoll struct {
		Attribute string `json:"attribute"`
		Pool      int    `json:"pool"`
		Dice      []int  `json:"rolls"`
		Best      int    `json:"best"`
		Crit      bool   `json:"crit"`
		Cost      int    `json:"stressCost"`
		Seed      string `json:"canvas_seed"`
	}
	stressEvent struct {
		Character string `json:"character_id"`
		Name      string `json:"character_name"`
		Reason    string `json:"reason"` // push, assist, resist
		Old       int    `json:"old"`
		Delta     int    `json:"delta"`
		New       int    `json:"new"`
		Overflow  bool   `json:"overflow"`
	}
	// traumaChoice — кому мастер обязан выбрать травму. Trauma пуста, пока он не решил.
	traumaChoice struct {
		Character string   `json:"character_id"`
		Name      string   `json:"character_name"`
		Had       []string `json:"had"`
		Trauma    string   `json:"trauma"`
	}
)

func (Deed) Key() string { return "blades.roll_action" }

func (Deed) Offer(scene *rules.Scene) (rules.Offer, bool) {
	return rules.Offer{Title: "Действие", Description: "Бросок действия"}, rules.Text(scene.Data["mode"]) != modeRest
}

func (Deed) Visible(t *rules.Turn) []string {
	var c deedContext
	_ = t.LoadContext(&c)
	switch t.Workflow.StageKey {
	case stageChoose:
		return []string{t.Participants.Initiator}
	case stagePosition:
		return []string{t.Participants.GM}
	case stageWrap: // игрок видит, что выпало, пока мастер подводит итог
		return rules.Uniq(t.Participants.GM, c.User)
	case stageHelp:
		return []string{c.Mods.HelperUser}
	case done:
		return rules.Uniq(t.Participants.GM, c.User, t.Participants.Initiator)
	}
	if c.User == "" {
		return []string{t.Participants.GM}
	}
	return []string{c.User}
}

func (Deed) Start(t *rules.Turn) error {
	if !t.IsGM() && t.CharacterOf(t.Actor) == nil {
		return rules.Refuse("", "У вас нет персонажа в этой сцене")
	}
	t.Begin(stageChoose, deedContext{})
	return nil
}

func (Deed) Submit(t *rules.Turn) error {
	var c deedContext
	if err := t.LoadContext(&c); err != nil {
		return err
	}
	err := error(nil)
	switch t.Workflow.StageKey {
	case stageChoose:
		err = c.choose(t)
	case stagePosition:
		err = c.setPosition(t)
	case stageMods:
		err = c.setMods(t)
	case stageHelp:
		err = c.answerHelp(t)
	case stageRoll:
		err = c.roll(t)
	case stageFallout:
		err = c.fallout(t)
	case stageResist:
		err = c.resist(t)
	case stageWrap:
		err = c.wrapUp(t)
	default:
		err = rules.ErrStage
	}
	if err == nil {
		t.SaveContext(c)
	}
	return err
}

// own — решает игрок этого персонажа, а за ничьего — мастер.
func (c *deedContext) own(t *rules.Turn) error {
	if t.Actor == c.User || c.User == "" && t.IsGM() {
		return nil
	}
	return rules.Refuse("", "Это решает игрок персонажа «%s»", c.Name)
}

func (c *deedContext) choose(t *rules.Turn) error {
	hero := t.Character(rules.Text(t.Input["character_id"]))
	if hero == nil {
		return rules.Refuse("character_id", "Выберите персонажа")
	}
	user := t.PlayerOf(hero.ID)
	if !t.IsGM() && (t.Actor != user || t.Actor != t.Participants.Initiator) {
		return rules.Refuse("character_id", "«%s» — не ваш персонаж", hero.Name)
	}
	action := rules.Text(t.Input["action"])
	if titleOf(book.Actions, action) == "" {
		return rules.Refuse("action", "Выберите действие")
	}
	item := rules.Text(t.Input["item_id"])
	if item != "" && !carries(hero, item) {
		return rules.Refuse("item_id", "У персонажа «%s» нет этого предмета", hero.Name)
	}
	sheet := readHero(hero)
	*c = deedContext{Character: hero.ID, Name: hero.Name, User: user, Action: action, Rating: int(sheet.Actions[action]), Item: item}
	t.Workflow.StageKey = stagePosition
	return nil
}

func carries(hero *rules.Object, item string) bool {
	return slices.ContainsFunc(hero.Containers, func(box rules.Container) bool {
		return slices.ContainsFunc(box.Items, func(o rules.Object) bool { return o.ID == item })
	})
}

func (c *deedContext) setPosition(t *rules.Turn) error {
	if err := t.OnlyGM("Назначить позицию и эффект"); err != nil {
		return err
	}
	c.Position, c.Effect, c.Hint = rules.Text(t.Input["position"]), rules.Text(t.Input["effect"]), rules.Text(t.Input["consequence_hint"])
	if positions[c.Position] == "" {
		return rules.Refuse("position", "Выберите, насколько это опасно")
	}
	if effects[c.Effect] == "" {
		return rules.Refuse("effect", "Выберите эффект")
	}
	t.Workflow.StageKey = stageMods
	return nil
}

func (c *deedContext) setMods(t *rules.Turn) error {
	if err := c.own(t); err != nil {
		return err
	}
	if rules.Text(t.Input["choice"]) == "back" {
		t.Workflow.StageKey = stageChoose // услышав позицию, можно взяться за другое
		return nil
	}
	m := mods{Push: rules.Bool(t.Input["push"]), Bargain: rules.Bool(t.Input["devils_bargain"])}
	if m.Push && m.Bargain {
		return rules.Refuse("push", "Либо особое усилие, либо сделка с дьяволом: вместе нельзя")
	}
	if c.Mods = m; !rules.Bool(t.Input["help"]) {
		t.Workflow.StageKey = stageRoll
		return nil
	}
	helper := t.Character(rules.Text(t.Input["helper_character_id"]))
	if helper == nil || helper.ID == c.Character {
		return rules.Refuse("helper_character_id", "Выберите, кто помогает")
	}
	c.Mods.Help, c.Mods.Helper, c.Mods.HelperName, c.Mods.HelperUser = true, helper.ID, helper.Name, t.PlayerOf(helper.ID)
	if c.Mods.HelperUser == "" {
		c.Mods.HelperUser = t.Participants.GM
	}
	t.Workflow.StageKey = stageHelp
	return nil
}

func (c *deedContext) answerHelp(t *rules.Turn) error {
	if t.Actor != c.Mods.HelperUser {
		return rules.Refuse("", "Ответить должен игрок персонажа «%s»", c.Mods.HelperName)
	}
	if rules.Bool(t.Input["accept_help"]) {
		c.Mods.Confirmed = true
		t.Workflow.StageKey = stageRoll
		return nil
	}
	// Без помощи игрок может захотеть другого: пусть решит заново.
	c.Mods = mods{Push: c.Mods.Push, Bargain: c.Mods.Bargain, Declined: c.Mods.HelperName}
	t.Workflow.StageKey = stageMods
	return nil
}

func (c *deedContext) pool() int {
	n := c.Rating
	for _, extra := range []bool{c.Mods.Push, c.Mods.Bargain, c.Mods.Confirmed} {
		if extra {
			n++
		}
	}
	return n
}

// throw бросает кубики и берёт лучший. Без кубиков — два, и берётся худший.
func throw(t *rules.Turn, id, seed string, pool int) (roll rules.Roll, best int, crit bool, err error) {
	if pool <= 0 {
		if roll, err = t.Roll(id, seed, fmt.Sprintf("%dd6", worstOfNoDice)); err == nil {
			best = slices.Min(roll.Dice)
		}
		return roll, best, false, err
	}
	if roll, err = t.Roll(id, seed, fmt.Sprintf("%dd6", pool)); err != nil {
		return roll, 0, false, err
	}
	sixes := 0
	for _, die := range roll.Dice {
		if die == 6 {
			sixes++
		}
	}
	return roll, slices.Max(roll.Dice), sixes > 1, nil
}

func (c *deedContext) roll(t *rules.Turn) error {
	if err := c.own(t); err != nil {
		return err
	}
	if rules.Text(t.Input["choice"]) == "back" {
		t.Workflow.StageKey = stageMods
		return nil
	}
	seed := rules.Text(t.Input["canvas_seed"])
	if seed == "" {
		return rules.Refuse("canvas_seed", "Нарисуйте бросок")
	}
	roll, best, crit, err := throw(t, "deed", seed, c.pool())
	if err != nil {
		return err
	}
	outcome := "bad"
	switch {
	case crit:
		outcome = "crit"
	case best == 6:
		outcome = "good"
	case best >= 4:
		outcome = "mixed"
	}
	c.Roll = &deedRoll{Pool: c.pool(), Dice: roll.Dice, Best: best, Outcome: outcome, Seed: seed}
	t.LogRoll(roll, rules.RollLog{
		Title: c.title(), Kind: "blades.action", Seed: seed, Total: best, Outcome: outcomes[outcome],
		Meta: map[string]any{"character_id": c.Character, "character_name": c.Name, "seed_hash": roll.SeedHash},
	})
	// Стресс платят за сам бросок: пока его нет, передумать можно бесплатно.
	if c.Mods.Push {
		c.strain(t, c.Character, "push", pushStress)
	}
	if c.Mods.Confirmed {
		c.strain(t, c.Mods.Helper, "assist", helpStress)
	}
	if t.Workflow.StageKey = stageFallout; outcome == "good" || outcome == "crit" {
		t.Workflow.StageKey = stageWrap
	}
	return nil
}

// strain прибавляет стресс. Заполнился — он обнуляется, а персонаж получает травму.
func (c *deedContext) strain(t *rules.Turn, id, reason string, by int) {
	hero := t.Character(id)
	if hero == nil {
		return // персонаж успел уйти из сцены
	}
	sheet := readHero(hero)
	e := stressEvent{Character: id, Name: hero.Name, Reason: reason, Old: int(sheet.Stress), Delta: by}
	if e.New = max(0, e.Old+by); e.New >= stressMax {
		e.New, e.Overflow = 0, true
		// С четвёртой травмой персонаж выбывает: пятой не бывает.
		if len(sheet.Traumas) < traumaMax {
			c.Broken = append(c.Broken, traumaChoice{Character: id, Name: hero.Name, Had: sheet.Traumas})
		}
	}
	c.Stress = append(c.Stress, e)
	if e.New != e.Old {
		t.Set(rules.Character, id, e.New, "stress")
	}
}

func (c *deedContext) fallout(t *rules.Turn) error {
	if err := c.own(t); err != nil {
		return err
	}
	switch rules.Text(t.Input["choice"]) {
	case "accept":
		t.Workflow.StageKey = stageWrap
	case "resist":
		t.Workflow.StageKey = stageResist
	default:
		return rules.Refuse("choice", "Примите последствия или сопротивляйтесь")
	}
	return nil
}

func (c *deedContext) resist(t *rules.Turn) error {
	if err := c.own(t); err != nil {
		return err
	}
	if rules.Text(t.Input["choice"]) == "accept" {
		t.Workflow.StageKey = stageWrap
		return nil
	}
	attribute := rules.Text(t.Input["attribute"])
	if titleOf(book.Attributes, attribute) == "" {
		return rules.Refuse("attribute", "Выберите, чем сопротивляться")
	}
	seed := rules.Text(t.Input["canvas_seed"])
	if seed == "" {
		return rules.Refuse("canvas_seed", "Нарисуйте бросок")
	}
	hero := t.Character(c.Character)
	if hero == nil {
		return rules.Refuse("", "Персонажа «%s» уже нет в сцене", c.Name)
	}
	sheet := readHero(hero)
	pool := sheet.attribute(attribute)
	roll, best, crit, err := throw(t, "resist", seed, pool)
	if err != nil {
		return err
	}
	cost := resistStress - best
	if crit {
		cost = -1 // две шестёрки не только ничего не стоят, но и снимают стресс
	}
	c.Resist = &resistRoll{Attribute: attribute, Pool: pool, Dice: roll.Dice, Best: best, Crit: crit, Cost: cost, Seed: seed}
	t.LogRoll(roll, rules.RollLog{
		Title: c.Name + ": сопротивление, " + titleOf(book.Attributes, attribute), Kind: "blades.resist", Seed: seed, Total: best,
		Outcome: fmt.Sprintf("стресс %+d", cost),
		Meta:    map[string]any{"character_id": c.Character, "character_name": c.Name, "seed_hash": roll.SeedHash},
	})
	c.strain(t, c.Character, "resist", cost)
	t.Workflow.StageKey = stageWrap
	return nil
}

func (c *deedContext) wrapUp(t *rules.Turn) error {
	if err := t.OnlyGM("Подвести итог"); err != nil {
		return err
	}
	chosen := rules.Map(t.Input["traumas"])
	for i := range c.Broken {
		b := &c.Broken[i]
		trauma := rules.Text(chosen[b.Character])
		if titleOf(book.Traumas, trauma) == "" {
			return rules.Refuse("traumas", "Выберите травму: %s", b.Name)
		}
		hero := t.Character(b.Character)
		if hero == nil {
			continue
		}
		had := readHero(hero).Traumas
		if slices.Contains(had, trauma) {
			return rules.Refuse("traumas", "У персонажа «%s» уже есть эта травма", b.Name)
		}
		b.Trauma = trauma
		t.Set(rules.Character, hero.ID, append(slices.Clone(had), trauma), "traumas")
		t.Log(fmt.Sprintf("%s получает травму: %s", hero.Name, titleOf(book.Traumas, trauma)), "trauma")
	}
	c.Summary = rules.Text(t.Input["summary"])
	t.Finish(done)
	return nil
}

func (c *deedContext) title() string { return c.Name + ": " + titleOf(book.Actions, c.Action) }

func tellAction(p rules.Played) *rules.Entry {
	var c deedContext
	if p.ActionKey != (Deed{}).Key() || p.Workflow.Status != rules.Completed || rules.Decode(p.Workflow.Context, &c) != nil || c.Roll == nil {
		return nil
	}
	dice := func(list []int) string { return strings.Trim(strings.ReplaceAll(fmt.Sprint(list), " ", ", "), "[]") }
	entry := &rules.Entry{Title: c.title(), Seeds: rules.Uniq(c.Roll.Seed)}
	entry.Lines = append(entry.Lines, fmt.Sprintf("Позиция: %s, эффект: %s. Выпало %s — %s",
		positions[c.Position], effects[c.Effect], dice(c.Roll.Dice), outcomes[c.Roll.Outcome]))
	if c.Mods.Confirmed {
		entry.Lines = append(entry.Lines, "Помогает "+c.Mods.HelperName)
	}
	if r := c.Resist; r != nil {
		entry.Seeds = append(entry.Seeds, r.Seed)
		entry.Lines = append(entry.Lines, fmt.Sprintf("Сопротивление (%s): выпало %s, стресс %+d", titleOf(book.Attributes, r.Attribute), dice(r.Dice), r.Cost))
	}
	for _, b := range c.Broken {
		entry.Lines = append(entry.Lines, fmt.Sprintf("%s получает травму: %s", b.Name, titleOf(book.Traumas, b.Trauma)))
	}
	if text := p.Names.Clean(c.Summary); text != "" {
		entry.Lines = append(entry.Lines, text)
	}
	return entry
}
