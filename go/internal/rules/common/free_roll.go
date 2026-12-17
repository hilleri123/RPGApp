// Package common — ходы, которые есть в любой системе.
package common

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"rpg/internal/rules"
)

const (
	freeDeclare = "common.free_dice_roll.declare"
	freeRoll    = "common.free_dice_roll.roll"
	freeResult  = "common.free_dice_roll.result"
)

// FreeRoll — «Свободный бросок»: заявка и любые кубы.
type FreeRoll struct{}

type freeContext struct {
	SceneID     string       `json:"scene_id"`
	Actor       string       `json:"actor_user_id"`
	Declaration string       `json:"declaration"`
	Expression  string       `json:"expression"`
	Roll        *freeOutcome `json:"roll"`
}

type freeOutcome struct {
	Seed       string `json:"roll_seed"`
	Dice       []int  `json:"dice"`
	Total      int    `json:"total"`
	Expression string `json:"expression"`
}

func (FreeRoll) Key() string { return "common.free_dice_roll" }

func (FreeRoll) Offer(*rules.Scene) (rules.Offer, bool) {
	return rules.Offer{Title: "Свободный бросок", Description: "Бросок произвольных кубов с описанием заявки и seed-рисунком"}, true
}

// Visible: заявку и рисунок видит только бросающий, итог — весь стол.
func (FreeRoll) Visible(t *rules.Turn) []string {
	if t.Workflow.StageKey == freeResult {
		return nil
	}
	var c freeContext
	if t.LoadContext(&c) == nil && c.Actor != "" {
		return []string{c.Actor}
	}
	return []string{t.Participants.Initiator}
}

func (FreeRoll) Start(t *rules.Turn) error {
	t.Begin(freeDeclare, freeContext{SceneID: t.Scene.ID, Actor: t.Actor, Expression: "1d6"})
	return nil
}

func (FreeRoll) Patch(t *rules.Turn) error {
	if t.Workflow.StageKey != freeDeclare {
		return rules.Refuse("", "На этой стадии черновик не сохраняется")
	}
	c, err := ownFreeRoll(t)
	if err != nil {
		return err
	}
	c.read(t.Input)
	if t.Input["expression"] != nil {
		if err := checkDice(c.Expression); err != nil {
			return err
		}
	}
	t.SaveContext(c)
	return nil
}

func (FreeRoll) Submit(t *rules.Turn) error {
	var c freeContext
	if err := t.LoadContext(&c); err != nil {
		return err
	}
	switch t.Workflow.StageKey {
	case freeDeclare:
		c, err := ownFreeRoll(t)
		if err != nil {
			return err
		}
		c.read(t.Input)
		if err := checkDice(c.Expression); err != nil {
			return err
		}
		t.SaveContext(c)
		t.Stage("rollSpec", map[string]any{
			"expression": c.Expression, "count": nil, "sides": nil,
			"modifiers": []any{}, "interpreter": "generic", "layout": "combined",
		})
		t.Workflow.StageKey = freeRoll
		return nil

	case freeRoll:
		c, err := ownFreeRoll(t)
		if err != nil {
			return err
		}
		return c.roll(t)

	case freeResult:
		if t.Actor != c.Actor && !t.IsGM() {
			return rules.Refuse("", "Закрыть бросок может мастер или тот, кто бросал")
		}
		t.Finish("completed")
		return nil
	}
	return rules.Refuse("", "Неизвестная стадия броска")
}

func (c *freeContext) roll(t *rules.Turn) error {
	seed, _ := t.Input["roll_seed"].(string)
	if seed == "" {
		return rules.Refuse("roll_seed", "Нарисуйте бросок")
	}
	roll, err := t.Roll("roll", seed, c.Expression)
	if err != nil {
		return err
	}
	c.Roll = &freeOutcome{Seed: seed, Dice: roll.Dice, Total: roll.Total, Expression: c.Expression}
	t.SaveContext(c)
	// Ход остаётся открытым: итог в общем окне видят все.
	t.Workflow.StageKey = freeResult

	declared := strings.TrimSpace(c.Declaration)
	title := fmt.Sprintf("Свободный бросок (%s)", c.Expression)
	if declared != "" {
		title = declared
		if runes := []rune(declared); len(runes) > 120 {
			title = string(runes[:120])
		}
	}
	meta := map[string]any{"expression": c.Expression, "declaration": c.Declaration, "seed_hash": roll.SeedHash}
	if hero := t.CharacterOf(c.Actor); hero != nil {
		meta["character_id"], meta["character_name"] = hero.ID, hero.Name
	}
	t.LogRoll(roll, rules.RollLog{Title: title, Kind: "common.free_dice_roll", Seed: seed, Total: roll.Total, Meta: meta})
	if declared != "" {
		t.Log("Заявка: "+declared, "free_dice_roll")
	}
	return nil
}

func ownFreeRoll(t *rules.Turn) (c freeContext, err error) {
	if err = t.LoadContext(&c); err == nil && t.Actor != c.Actor {
		err = rules.Refuse("", "Это чужой бросок")
	}
	return c, err
}

func (c *freeContext) read(input map[string]any) {
	if text, ok := input["declaration"].(string); ok {
		c.Declaration = text
	}
	if text := rules.Text(input["expression"]); text != "" {
		c.Expression = text
	} else if input["expression"] != nil {
		c.Expression = "1d6"
	}
}

var diceForm = regexp.MustCompile(`(?i)^\s*(\d+)\s*d\s*(\d+)\s*$`)

func checkDice(expression string) error {
	found := diceForm.FindStringSubmatch(expression)
	if found == nil {
		return rules.Refuse("expression", "Неверный формат: используйте NdM (например 1d6, 3d8)")
	}
	count, errCount := strconv.Atoi(found[1])
	sides, errSides := strconv.Atoi(found[2])
	if errCount != nil || count < 1 || count > 100 {
		return rules.Refuse("expression", "Число кубов должно быть от 1 до 100")
	}
	if errSides != nil || sides < 2 || sides > 1000 {
		return rules.Refuse("expression", "Число граней должно быть от 2 до 1000")
	}
	return nil
}
