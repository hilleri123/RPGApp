package gumshoe

import "rpg/internal/rules"

// game — чем игра отличается от остальных.
type game struct {
	ID string
	// Investigative и General — сколько очков раздаёт новый персонаж.
	Investigative, General int
	// Bonus — прибавки нового персонажа. Derive пересчитывает прибавки при каждом сохранении карточки.
	Bonus  map[string]int
	Derive func(*heroSheet)
	// Tasks — у персонажа есть личные задания и бонусы за них.
	Tasks bool
}

var games = []game{
	{ID: "gumshoe", Investigative: 15, General: 30},
	{ID: "gumshoe_with_tasks", Investigative: 15, General: 30, Tasks: true},
	{ID: "ezoterrorists", Investigative: 20, General: 40, Bonus: map[string]int{"occult": 1}, Derive: ezoterroristBonuses},
	{ID: "trail_of_cthulhu", Investigative: 10, General: 65},
}

// Systems — все игры на GUMSHOE.
func Systems() []rules.System {
	out := []rules.System{}
	for _, g := range games {
		skills := load(g.ID)
		actions := []rules.Action{Attack{skills: skills}, Contest{skills: skills}, Investigate{skills: skills}, Dialog{skills: skills}, Terrify{}}
		if g.Tasks {
			actions = append(actions, TaskBonus{})
		}
		out = append(out, rules.System{
			ID: g.ID, Actions: actions, Sheets: g.sheets(skills),
			TellAction: tell{skills}.action, TellCharacter: tell{skills}.character,
		})
	}
	return out
}

// Когда и кому предлагать ход в сцене.

func (Attack) Offer(scene *rules.Scene) (rules.Offer, bool) {
	return rules.Offer{Title: "Атаковать", Description: "Персонаж атакует NPC с выбранным оружием"}, len(scene.NPCs) > 0
}

func (Contest) Offer(*rules.Scene) (rules.Offer, bool) {
	return rules.Offer{Title: "Состязание", MasterOnly: true, Description: "Соревновательный бросок между двумя участниками"}, true
}

func (Investigate) Offer(scene *rules.Scene) (rules.Offer, bool) {
	return rules.Offer{
		Title: "Расследовать", MasterOnly: true, Description: "Игрок преодолевает препятствие, тратя investigative очки",
	}, len(scene.Obstacles) > 0
}

func (Dialog) Offer(*rules.Scene) (rules.Offer, bool) {
	return rules.Offer{Title: "Разговор с НПС", MasterOnly: true, Description: "Разговор с НПС, трата навыков на получение информации"}, true
}

func (Terrify) Offer(*rules.Scene) (rules.Offer, bool) {
	return rules.Offer{Title: "Terrify", MasterOnly: true, Description: "Проверка ужаса — персонажи бросают против урона по стабильности"}, true
}

func (TaskBonus) Offer(*rules.Scene) (rules.Offer, bool) {
	return rules.Offer{Title: "Выполнить задание", PlayerOnly: true, Description: "Игрок считает, что он выполнил задание"}, true
}
