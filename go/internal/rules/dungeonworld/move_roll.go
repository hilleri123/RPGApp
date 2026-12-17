package dungeonworld

import (
	"cmp"
	"fmt"
	"slices"

	"rpg/internal/rules"
)

// appetites — «Геркулесовы аппетиты»: варвар бросает к6 и к8 вместо двух к6.
const appetites = "barbarian_herculean_appetites"

func (m *moveTurn) roll() error {
	hero, r := m.hero(), &m.e.Roll
	if hero == nil {
		return rules.Refuse("actor", "Персонажа нет в этой сцене")
	}
	seed, _ := m.Input["roll_seed"].(string)
	if seed == "" {
		return rules.Refuse("roll_seed", "Нарисуйте бросок")
	}
	expression, hungry := "2d6", rules.Bool(m.Input["appetite_dice"]) && slices.Contains(rules.IDs(hero.Data["moves"]), appetites)
	if hungry {
		expression = "1d6+1d8"
	}
	roll, err := m.Roll("roll", seed, expression)
	if err != nil {
		return err
	}

	r.Seed, r.Dice, r.Sides = seed, roll.Dice, roll.Sides
	r.Appetite = hungry && r.Dice[0] > r.Dice[1]
	own := roll.Total + r.Modifier + r.Local + r.Aid
	r.Total = own + m.e.Bonus
	label := "6- miss"
	switch r.Outcome = miss; {
	case r.Total >= 10:
		r.Outcome, label = fullHit, "10+ hit"
	case r.Total >= 7:
		r.Outcome, label = partialHit, "7-9 hit"
	}
	r.Text = fmt.Sprintf("%s: %d+%d %+d %+d %+d = %d", label, r.Dice[0], r.Dice[1], r.Modifier, r.Local, r.Aid, own)
	if r.Appetite {
		r.Text += fmt.Sprintf(". Последствие: к6 (%d) выше к8 (%d)", r.Dice[0], r.Dice[1])
	}
	if m.e.Bonus != 0 {
		r.Text += fmt.Sprintf(" (%+d бонус ресурсов = %d)", m.e.Bonus, r.Total)
	}
	burnBonuses(m.Turn, hero, r.Spend)

	m.LogRoll(roll, rules.RollLog{
		Title: m.e.Moves[0].Title + " · " + expression, Kind: "dice.roll", Seed: seed, Outcome: string(r.Outcome), Total: r.Total,
		Meta: map[string]any{
			"stat_id": r.Stat, "expression": expression, "dice_sides": r.Sides, "appetite_complication": r.Appetite,
			"system_id": "pbta.dungeon_world", "seed_hash": cmp.Or(roll.Gesture, roll.SeedHash), "character_id": hero.ID,
		},
	})
	m.Log(r.Text, "roll")
	return m.openChanges()
}

// openChanges — бросок позади: что говорит ход и что он выдаёт.
func (m *moveTurn) openChanges() error {
	hero := m.hero()
	if hero == nil {
		return rules.Refuse("actor", "Персонажа нет в этой сцене")
	}
	outcome, known := string(m.e.Roll.Outcome), movesOf(hero.Data)
	if m.e.SpellEntry != "" {
		m.e.ForgetsSpell = outcome != fullHit
	}
	c, templates := changes{Mode: "edit"}, []map[string]any{}
	for _, chosen := range m.e.Moves {
		i := slices.IndexFunc(known, func(k Move) bool { return k.ID == chosen.ID })
		if i < 0 {
			continue
		}
		move := known[i]
		byTier := map[string]string{fullHit: move.Effect10, partialHit: move.Effect7, miss: move.Effect6}
		for _, text := range []string{move.Effect, byTier[outcome]} {
			if text != "" {
				m.e.Resolve.Lines = append(m.e.Resolve.Lines, fmt.Sprintf("[%s] %s", chosen.Title, text))
			}
		}
		for n, g := range move.Grants {
			templates = append(templates, map[string]any{
				"id": fmt.Sprintf("move:%s:%d", move.ID, n), "spec_id": g.SpecID, "amount": g.Amount,
				"description":    cmp.Or(g.Description, chosen.Title+": "+g.SpecID),
				"source_move_id": move.ID, "source_move_title": chosen.Title,
			})
			if line, ok := m.granted(g, chosen); ok && g.on(outcome) {
				line.ID = fmt.Sprintf("res_%d", len(c.Lines))
				line.Payload["draft_id"] = line.ID
				c.Lines = append(c.Lines, line)
			}
		}
	}
	m.Stage("grantTemplates", templates)
	m.saveChanges(c)
	m.open(moveAfter, stepChanges)
	return nil
}

// on — выдаёт ли ход ресурс при таком исходе. Пустой исход — ход без броска.
func (g Grant) on(outcome string) bool {
	tiers := map[string][]string{fullHit: {"10_plus", "any_hit", "any"}, partialHit: {"7_9", "any_hit", "any"}, miss: {"6_minus", "any"}, "": {"any"}}
	return len(g.OnTier) == 0 || slices.ContainsFunc(g.OnTier, func(t string) bool { return slices.Contains(tiers[outcome], t) })
}

// granted — строка заявки с тем, что выдал ход. Ресурсы бывают только у персонажей.
func (m *moveTurn) granted(g Grant, from moveRef) (changeLine, bool) {
	to := m.e.Hero
	if g.Target == "target" || g.Target == "enemy" {
		if m.e.TargetKind == "npc" {
			return changeLine{}, false
		}
		to = cmp.Or(m.e.TargetHero, to)
	}
	return changeLine{
		Kind: lineDraft, Status: "draft", Label: fmt.Sprintf("%s ×%d", g.SpecID, g.Amount),
		Target: changeTarget{Kind: "character", ID: string(to)},
		Payload: map[string]any{
			"move_id": from.ID, "move_title": from.Title, "spec_id": g.SpecID, "amount": g.Amount,
			"target_kind": "character", "target_id": to, "description": g.Description, "skipped": false, "confirmed": false,
		},
	}, true
}

// ── forward и ongoing ───────────────────────────────────────────────────────

// bonus — прибавка к броску на листе персонажа.
type bonus struct {
	ID     string
	Amount int
}

var bonusBuckets = []string{"temp_bonuses", "resources"}

func bonusID(bucket string, i int, raw map[string]any) string {
	return cmp.Or(rules.Text(raw["id"]), fmt.Sprintf("%s:%d", bucket, i))
}

func rollBonuses(data map[string]any) (out []bonus) {
	for _, bucket := range bonusBuckets {
		for i, item := range rules.List(rules.Map(data["state"])[bucket]) {
			raw := rules.Map(item)
			if spec, n := rules.Text(raw["spec_id"]), rules.Int(raw["amount"]); n > 0 && (spec == "forward" || spec == "ongoing") {
				out = append(out, bonus{bonusID(bucket, i, raw), n})
			}
		}
	}
	return out
}

func resourceSum(data map[string]any, spec string) (sum int) {
	for _, bucket := range bonusBuckets {
		for _, item := range rules.List(rules.Map(data["state"])[bucket]) {
			if raw := rules.Map(item); rules.Text(raw["spec_id"]) == spec {
				sum += max(0, rules.Int(raw["amount"]))
			}
		}
	}
	return sum
}

// burnBonuses: потраченный forward сгорает, ongoing остаётся, пока его не снимут.
func burnBonuses(t *rules.Turn, hero *rules.Object, spent []string) {
	for _, bucket := range bonusBuckets {
		had, left := rules.List(rules.Map(hero.Data["state"])[bucket]), []any{}
		for i, item := range had {
			raw := rules.Map(item)
			spec := rules.Text(raw["spec_id"])
			burns := spec == "forward" || spec != "ongoing" && rules.Text(raw["consume_on"]) == "roll"
			if !burns || !slices.Contains(spent, bonusID(bucket, i, raw)) {
				left = append(left, item)
			}
		}
		if len(left) < len(had) {
			t.Set(rules.Character, hero.ID, left, "state", bucket)
		}
	}
}
