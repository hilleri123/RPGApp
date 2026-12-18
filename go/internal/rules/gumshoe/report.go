package gumshoe

import (
	"cmp"
	"fmt"
	"strings"

	"rpg/internal/rules"
)

// tell — как рассказать в итогах игры о ходах и персонажах.
type tell struct{ skills *Skills }

func (w tell) action(p rules.Played) *rules.Entry {
	load := func(into any) bool {
		return p.Workflow.Status == rules.Completed && rules.Decode(p.Workflow.Context, into) == nil
	}
	var entry *rules.Entry
	switch p.ActionKey {
	case Attack{}.Key():
		var c attackContext
		if load(&c) {
			entry = w.attack(p, &c.Entry)
		}
	case Contest{}.Key():
		var c contestContext
		if load(&c) {
			entry = w.contest(&c.Entry)
		}
	case Terrify{}.Key():
		var c terrifyContext
		if load(&c) {
			entry = w.terrify(&c)
		}
	case Investigate{}.Key():
		var c investigateContext
		if load(&c) {
			entry = w.investigate(p, &c)
		}
	case Dialog{}.Key():
		var c dialogContext
		if load(&c) {
			entry = w.dialog(p, &c.Entry)
		}
	}
	// Ход, закрытый на полпути, рассказать нечем.
	if entry == nil || len(entry.Lines) == 0 {
		return nil
	}
	return entry
}

func (tell) attack(p rules.Played, e *attackEntry) *rules.Entry {
	who := cmp.Or(e.AttackerName, p.Names[cmp.Or(e.NPC, e.Character)], "Кто-то")
	entry := &rules.Entry{Title: fmt.Sprintf("Атака: %s → %s", who, e.targetName())}
	for _, line := range []string{e.Text, e.DamageText} {
		if line != "" {
			entry.Lines = append(entry.Lines, line)
		}
	}
	entry.Seeds = rules.Uniq(e.Seed, e.DamageSeed)
	return entry
}

func (w tell) contest(e *contestEntry) *rules.Entry {
	entry := &rules.Entry{Title: fmt.Sprintf("Состязание, %s: %s и %s", w.skills.title(e.Skill), e.A.Name, e.B.Name)}
	if e.B.nobody() {
		entry.Title = fmt.Sprintf("Проверка, %s: %s", w.skills.title(e.Skill), e.A.Name)
	}
	for _, r := range e.Rounds {
		entry.Lines = append(entry.Lines, r.Text)
		entry.Seeds = append(entry.Seeds, rules.Uniq(r.A.Seed, r.B.Seed)...)
	}
	if winner := map[string]string{"a": e.A.Name, "b": e.B.Name, "draw": "ничья"}[e.Winner]; winner != "" && len(e.Rounds) > 1 {
		entry.Lines = append(entry.Lines, "Итог: "+winner)
	}
	return entry
}

func (tell) terrify(c *terrifyContext) *rules.Entry {
	entry := &rules.Entry{Title: "Проверка ужаса"}
	for _, target := range c.Targets {
		if target.Total == nil {
			continue
		}
		line := fmt.Sprintf("%s: %d, устоял", target.Name, *target.Total)
		if target.Loss > 0 {
			line = fmt.Sprintf("%s: %d, провал, самообладание −%d", target.Name, *target.Total, target.Loss)
		}
		entry.Lines = append(entry.Lines, line)
		entry.Seeds = append(entry.Seeds, target.Seed)
	}
	entry.Seeds = rules.Uniq(entry.Seeds...)
	return entry
}

func (w tell) investigate(p rules.Played, c *investigateContext) *rules.Entry {
	if c.Obstacle == nil {
		return nil
	}
	entry := &rules.Entry{Title: fmt.Sprintf("Расследование: %s", cmp.Or(c.Obstacle.Name, p.Names[c.Entry.Obstacle], "улики"))}
	who := cmp.Or(p.Names[c.Entry.Character], "Сыщик")
	for _, b := range c.Entry.Bought {
		line := fmt.Sprintf("%s, %s −%d: %s", who, w.skills.title(b.Skill), b.Cost, b.Clue)
		if info := p.Names.Clean(b.Info); info != "" {
			line += " — " + info
		}
		entry.Lines = append(entry.Lines, line)
	}
	return entry
}

func (w tell) dialog(p rules.Played, e *dialogEntry) *rules.Entry {
	names := []string{}
	for _, id := range e.NPCs {
		names = append(names, p.Names[id])
	}
	entry := &rules.Entry{Title: "Разговор: " + cmp.Or(strings.Join(rules.Uniq(names...), ", "), "NPC")}
	for _, s := range e.Spent {
		line := fmt.Sprintf("%s, %s −%d", cmp.Or(p.Names[s.Character], "Персонаж"), w.skills.title(s.Skill), s.Cost)
		if note := p.Names.Clean(s.Note); note != "" {
			line += ": " + note
		}
		entry.Lines = append(entry.Lines, line)
	}
	return entry
}

func (w tell) character(hero rules.Object) []rules.Row {
	rows := []rules.Row{}
	have, invested, gift := rules.Map(hero.Data["skills"]), rules.Map(hero.Data["initial_skills"]), rules.Map(hero.Data["bonus_skills"])
	for _, id := range []string{health, stability} {
		now, ok := rules.ParseInt(have[id])
		if !ok {
			continue
		}
		text := fmt.Sprint(now)
		if most := rules.Int(invested[id]) + rules.Int(gift[id]); most >= now && most > 0 {
			text = fmt.Sprintf("%d из %d", now, most)
		}
		rows = append(rows, rules.Row{w.skills.title(id), text})
	}
	wounds := []string{}
	for _, item := range rules.List(hero.Data["injuries"]) {
		if text := rules.Text(rules.Map(item)["text"]); text != "" {
			wounds = append(wounds, text)
		}
	}
	if len(wounds) > 0 {
		rows = append(rows, rules.Row{"Раны", strings.Join(wounds, ", ")})
	}
	return rows
}
