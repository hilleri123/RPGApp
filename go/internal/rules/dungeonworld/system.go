// Package dungeonworld — правила Dungeon World.
package dungeonworld

import (
	"slices"

	"rpg/internal/rules"
)

// System — Dungeon World целиком.
func System() rules.System {
	return rules.System{
		ID:            "dungeon_world",
		Actions:       []rules.Action{PerformMove{}, IssueChanges{}, PrepareSpells{}, LevelUp{}, GrantXP{}, RollInitiative{}, InitiativeTurn{}},
		Sheets:        sheets(),
		TellAction:    tellAction,
		TellCharacter: tellCharacter,
	}
}

// Когда и кому предлагать ход в сцене.

func (PerformMove) Offer(*rules.Scene) (rules.Offer, bool) {
	return rules.Offer{Title: "Perform move", Description: "Resolve a PbtA move with roll, choices, effects, and result"}, true
}

func (IssueChanges) Offer(*rules.Scene) (rules.Offer, bool) {
	return rules.Offer{
		Title: "Заявки на изменение", MasterOnly: true,
		Description: "Сразу объявить урон, лечение и другие изменения. Кубы кидает игрок.",
	}, true
}

func (PrepareSpells) Offer(scene *rules.Scene) (rules.Offer, bool) {
	return rules.Offer{Title: "Подготовить заклинания", Description: "Заучивание: отметить prepared, мастер подтверждает"},
		sceneMode(scene) == "camp" && someone(scene, func(data map[string]any) bool { return len(spellsOf(data)) > 0 })
}

func (LevelUp) Offer(scene *rules.Scene) (rules.Offer, bool) {
	return rules.Offer{Title: "Повышение уровня", Description: "Игрок выбирает бонусы, мастер подтверждает (параллельно по игрокам)"},
		someone(scene, canLevelUp)
}

func (GrantXP) Offer(*rules.Scene) (rules.Offer, bool) {
	return rules.Offer{Title: "Выдать опыт", MasterOnly: true, Description: "Мастер отмечает, кому и за что выдать опыт"}, true
}

func (RollInitiative) Offer(scene *rules.Scene) (rules.Offer, bool) {
	return rules.Offer{
		Title: "Инициатива", MasterOnly: true,
		Description: "Игроки бросают за персонажей, мастер — за NPC; затем мастер выравнивает порядок",
	}, queueAllowed(scene) && len(present(scene)) > 0
}

func (InitiativeTurn) Offer(scene *rules.Scene) (rules.Offer, bool) {
	return rules.Offer{
		Title: "Очередь ходов", MasterOnly: true,
		Description: "Передать ход дальше, вернуться назад, выбрать участника или закончить бой",
	}, queueAllowed(scene) && len(queueOf(scene).Order) > 0
}

func someone(scene *rules.Scene, fits func(map[string]any) bool) bool {
	return slices.ContainsFunc(scene.Characters, func(hero rules.Object) bool { return fits(hero.Data) })
}
