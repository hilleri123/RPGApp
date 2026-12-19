package gumshoe

import (
	"cmp"
	"fmt"

	"rpg/internal/rules"
)

// Terrify — «Terrify»: мастер пугает, каждый бросает за своего персонажа, провал отнимает самообладание.
type Terrify struct{ rules.NoDraft }

const (
	terrifySetup  = "gumshoe.terrify.setup"
	terrifyRoll   = "gumshoe.terrify.roll"
	terrifyResult = "gumshoe.terrify.result"

	// Порог, если мастер не назвал свой. Устоял тот, у кого вышло столько или больше.
	terrifyThreshold = 4
)

type (
	terrifyContext struct {
		SceneID   string   `json:"sceneId"`
		Damage    int      `json:"damage"`
		Threshold int      `json:"threshold"`
		Targets   []scared `json:"targets"`
	}
	scared struct {
		Character string `json:"characterId"`
		// User — кто бросает: игрок, а за персонажа без игрока — мастер.
		User   string `json:"userId"`
		Name   string `json:"name"`
		Dice   []int  `json:"dice"`
		Total  *int   `json:"total"`
		Passed *bool  `json:"passed"`
		Spent  int    `json:"spent_stability"`
		Loss   int    `json:"stability_loss"`
		Seed   string `json:"canvas_seed"`
	}
)

func (Terrify) Key() string { return "gumshoe.terrify" }

func (Terrify) Visible(t *rules.Turn) []string {
	ids := []string{t.Participants.GM}
	var c terrifyContext
	if t.Workflow.Status != rules.Completed && t.LoadContext(&c) == nil {
		for _, target := range c.Targets {
			ids = append(ids, target.User)
		}
	}
	return rules.Uniq(ids...)
}

func (Terrify) Start(t *rules.Turn) error {
	if err := t.OnlyGM("Напугать"); err != nil {
		return err
	}
	t.Begin(terrifySetup, terrifyContext{SceneID: t.Scene.ID, Threshold: terrifyThreshold})
	return nil
}

func (Terrify) Submit(t *rules.Turn) error {
	var c terrifyContext
	if err := t.LoadContext(&c); err != nil {
		return err
	}
	var err error
	switch t.Workflow.StageKey {
	case terrifySetup:
		err = c.setup(t)
	case terrifyRoll:
		err = c.roll(t)
	case terrifyResult:
		if err = t.OnlyGM("Закончить проверку"); err == nil {
			for _, target := range c.Targets {
				add(t, rules.Character, t.Character(target.Character), stability, -target.Loss-target.Spent)
			}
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

func (c *terrifyContext) setup(t *rules.Turn) error {
	if err := t.OnlyGM("Настроить проверку"); err != nil {
		return err
	}
	if c.Damage = rules.Int(t.Input["damage"]); c.Damage <= 0 {
		return rules.Refuse("damage", "Укажите, сколько самообладания можно потерять")
	}
	// У хода, открытого до появления порога, его ещё нет.
	c.Threshold = cmp.Or(c.Threshold, terrifyThreshold)
	if sent := t.Input["threshold"]; sent != nil {
		if c.Threshold = rules.Int(sent); c.Threshold < 1 {
			return rules.Refuse("threshold", "Порог — не меньше единицы")
		}
	}
	chosen := rules.IDs(t.Input["selected_ids"])
	if len(chosen) == 0 {
		for _, hero := range t.Scene.Characters {
			chosen = append(chosen, hero.ID)
		}
	}
	c.Targets = nil
	for _, hero := range t.Scene.Characters {
		for _, id := range chosen {
			if hero.ID == id {
				c.Targets = append(c.Targets, scared{
					Character: id, User: cmp.Or(t.PlayerOf(id), t.Participants.GM), Name: hero.Name,
				})
			}
		}
	}
	if len(c.Targets) == 0 {
		return rules.Refuse("selected_ids", "Выберите, кого пугают")
	}
	t.Workflow.StageKey = terrifyRoll
	return nil
}

func (c *terrifyContext) roll(t *rules.Turn) error {
	seeds, spent := rules.Map(t.Input["seeds"]), rules.Map(t.Input["spentStability"])
	mine, asks := []*scared{}, []rules.Ask{}
	for i := range c.Targets {
		target := &c.Targets[i]
		if target.User != t.Actor || len(target.Dice) > 0 {
			continue
		}
		seed := rules.Text(seeds[target.Character])
		if seed == "" {
			return rules.Refuse("seeds", "Нарисуйте бросок за персонажа %s", target.Name)
		}
		have := max(0, points(t.Character(target.Character), stability))
		if target.Spent = rules.Int(spent[target.Character]); target.Spent < 0 || target.Spent > have {
			return rules.Refuse("spentStability", "%s: самообладания осталось %d", target.Name, have)
		}
		target.Seed = seed
		mine = append(mine, target)
		asks = append(asks, rules.Ask{ID: target.Character, Expression: "1d6", Seed: seed, Salt: target.Character})
	}
	if len(mine) == 0 {
		return rules.Refuse("", "Сейчас бросаете не вы")
	}
	rolls, err := t.RollAll(asks...)
	if err != nil {
		return err
	}
	for _, target := range mine {
		roll := rolls[target.Character]
		total := roll.Total + target.Spent
		passed, outcome := total >= cmp.Or(c.Threshold, terrifyThreshold), "устоял"
		if target.Loss = 0; !passed {
			target.Loss, outcome = c.Damage, "провал"
		}
		target.Dice, target.Total, target.Passed = roll.Dice, &total, &passed
		t.LogRoll(roll, rules.RollLog{
			Title: fmt.Sprintf("Проверка ужаса: %s", target.Name), Kind: "gumshoe.terrify", Seed: target.Seed, Outcome: outcome, Total: total,
			Meta: map[string]any{"expression": "1d6", "character_id": target.Character, "seed_hash": cmp.Or(roll.Gesture, roll.SeedHash)},
		})
	}
	for _, target := range c.Targets {
		if len(target.Dice) == 0 {
			return nil // остальные ещё бросают
		}
	}
	t.Workflow.StageKey = terrifyResult
	return nil
}
