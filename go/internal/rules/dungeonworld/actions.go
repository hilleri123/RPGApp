package dungeonworld

import "rpg/internal/rules"

// Actions — все ходы Dungeon World.
func Actions() []rules.Action {
	return []rules.Action{GrantXP{}, RollInitiative{}, InitiativeTurn{}, PrepareSpells{}, LevelUp{}}
}
