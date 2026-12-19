package dungeonworld

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"rpg/internal/rules"
)

// Итоги игры: как рассказать в PDF о ходе и о персонаже.

func tellAction(p rules.Played) *rules.Entry {
	stage := p.Workflow.StageData
	switch p.ActionKey {
	case "perform_move":
		return tellMove(p)
	case "issue_changes":
		if lines, seeds := tellChanges(p); len(lines) > 0 {
			return &rules.Entry{Title: "Последствия", Lines: lines, Seeds: seeds}
		}
	case "grant_xp":
		who, given := []string{}, rules.IDs(stage["character_ids"])
		for _, item := range rules.List(stage["characters"]) {
			if hero := rules.Map(item); len(given) == 0 || slices.Contains(given, rules.Text(hero["id"])) {
				who = append(who, rules.Text(hero["name"]))
			}
		}
		line := fmt.Sprintf("+%d опыта", rules.Int(stage["amount"]))
		if len(who) > 0 {
			line += ": " + strings.Join(who, ", ")
		}
		lines := []string{line}
		if why := p.Names.Clean(rules.Text(stage["comment"])); why != "" {
			lines = append(lines, why)
		}
		return &rules.Entry{Title: "Опыт", Lines: lines}
	}
	return nil
}

func tellMove(p rules.Played) *rules.Entry {
	stages := rules.Map(p.Workflow.StageData["stages"])
	declared := rules.Map(stages[stepDeclare])
	chosen, titles := []Move{}, []string{}
	for _, id := range rules.IDs(declared["move_ids"]) {
		for _, item := range rules.List(p.Workflow.StageData["moves"]) {
			var move Move
			if rules.Decode(item, &move) == nil && move.ID == id {
				chosen, titles = append(chosen, move), append(titles, move.Title)
			}
		}
	}
	entry := &rules.Entry{Title: cmp.Or(strings.Join(titles, " + "), "Ход")}
	if spell := rules.Text(declared["cast_spell_title"]); spell != "" {
		entry.Title += ": " + spell
	}

	// У игр, сыгранных до переноса правил в сервис, бросок лежит и в стадии: картинка — по её рисунку.
	roll := rules.Map(stages[moveRoll])
	if roll == nil {
		roll = rules.Map(rules.Map(p.Workflow.Context["entry"])["roll"])
	}
	if dice := rules.List(roll["dice"]); len(dice) > 0 {
		outcome, shown := rules.Text(roll["outcome"]), []string{}
		if outcome == "miss" {
			outcome = miss
		}
		for _, d := range dice {
			shown = append(shown, fmt.Sprint(rules.Int(d)))
		}
		expression := rules.Text(roll["expression"])
		if expression == "" {
			expression = "2d6"
			if slices.ContainsFunc(rules.List(roll["dice_sides"]), func(s any) bool { return rules.Int(s) == 8 }) {
				expression = "1d6+1d8"
			}
		}
		line := fmt.Sprintf("%s: %s = %d", expression, strings.Join(shown, " + "), rules.Int(roll["total"]))
		words := map[string]string{fullHit: "10+, полный успех", partialHit: "7–9, частичный успех", miss: "6−, провал"}
		if word := words[outcome]; word != "" {
			line += " — " + word
		}
		entry.Lines = append(entry.Lines, line)
		if seed := rules.Text(roll["roll_seed"]); seed != "" {
			entry.Seeds = append(entry.Seeds, seed)
		}
		if len(chosen) > 0 {
			move := chosen[0]
			effect := map[string]string{fullHit: move.Effect10, partialHit: move.Effect7, miss: move.Effect6}[outcome]
			if effect == "" && outcome != miss {
				effect = move.Effect
			}
			if effect = p.Names.Clean(effect); effect != "" {
				entry.Lines = append(entry.Lines, effect)
			}
		}
	}
	lines, seeds := tellChanges(p)
	entry.Lines, entry.Seeds = append(entry.Lines, lines...), append(entry.Seeds, seeds...)
	return entry
}

// tellChanges — что изменилось: урон, лечение, ресурсы. Пропущенное мастером не считается.
// Рисунки называются, чтобы тот же бросок из журнала не попал в итоги второй раз.
func tellChanges(p rules.Played) (out, seeds []string) {
	manifest := rules.Map(rules.Map(p.Workflow.StageData["stages"])[stepChanges])
	for _, item := range rules.List(manifest["lines"]) {
		line := rules.Map(item)
		label, payload, dice := p.Names.Clean(rules.Text(line["label"])), rules.Map(line["payload"]), []string{}
		if label == "" || line["status"] == lineSkipped {
			continue
		}
		for _, d := range rules.List(payload["dice"]) {
			dice = append(dice, fmt.Sprint(rules.Int(d)))
		}
		if len(dice) > 0 && payload["total_raw"] != nil && !strings.Contains(label, "=") {
			label += fmt.Sprintf(": %s = %d", strings.Join(dice, " + "), rules.Int(payload["total_raw"]))
		}
		out = append(out, label)
		if seed := rules.Text(payload["roll_seed"]); seed != "" && len(dice) > 0 {
			seeds = append(seeds, seed)
		}
	}
	// Строка урона без броска, если ниже та же строка уже с костями, — лишняя.
	shown := []string{}
	for i, line := range out {
		if !slices.ContainsFunc(out[i+1:], func(next string) bool { return strings.HasPrefix(next, line+":") }) {
			shown = append(shown, line)
		}
	}
	return shown, seeds
}

func tellCharacter(hero rules.Object) []rules.Row {
	rows := []rules.Row{}
	add := func(title, format string, args ...any) {
		rows = append(rows, rules.Row{title, fmt.Sprintf(format, args...)})
	}
	class := playbookOf(hero.Data)
	if class != nil {
		title := class.Title
		for _, race := range class.Races {
			if race.ID == rules.Text(hero.Data["race_id"]) {
				title += ", " + race.Title
			}
		}
		add("Класс", "%s", title)
	}
	if level, ok := rules.ParseInt(hero.Data["level"]); ok {
		add("Уровень", "%d, опыт %d", level, hero.Int("xp"))
	}
	if hp, ok := rules.ParseInt(hero.Data["hp"]); ok {
		if most := hero.Int("max_hp"); most > 0 {
			add("Здоровье", "%d из %d", hp, most)
		} else {
			add("Здоровье", "%d", hp)
		}
	}
	if armor := hero.Int("armor_cache"); armor > 0 {
		add("Броня", "%d", armor)
	}
	wounds := []string{}
	for _, id := range rules.IDs(hero.Data["debilities"]) {
		for _, d := range debilities {
			if d.ID == id {
				wounds = append(wounds, d.Title)
			}
		}
	}
	if len(wounds) > 0 {
		add("Травмы", "%s", strings.Join(wounds, ", "))
	}
	if class != nil {
		for _, alignment := range class.Alignments {
			if alignment.ID == rules.Text(hero.Data["alignment_id"]) {
				add("Мировоззрение", "%s", alignment.Title)
			}
		}
	}
	return rows
}
