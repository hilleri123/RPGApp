package dungeonworld

import (
	"slices"

	"rpg/internal/rules"
)

// Очередь ходов лежит в data сцены: порядок, выпавшие итоги, чей ход и номер раунда.

const noQueueHere = "В лагере и в пути инициатива не ведётся — только в сцене действия"

type queue struct {
	Order  []string       `json:"order"`
	Values map[string]int `json:"values"`
	Active int            `json:"active_index"`
	Round  int            `json:"round"`
}

// queueAllowed: в лагере и в пути очереди нет. Записанная не стирается и вернётся вместе с боем.
func queueAllowed(scene *rules.Scene) bool { return sceneMode(scene) == "action" }

func queueOf(scene *rules.Scene) queue {
	raw := rules.Map(scene.Data["initiative"])
	q := queue{Order: rules.IDs(raw["order"]), Values: map[string]int{}, Active: rules.Int(raw["active_index"]), Round: max(1, rules.Int(raw["round"]))}
	for id, value := range rules.Map(raw["values"]) {
		q.Values[id] = rules.Int(value)
	}
	if q.Active < 0 || q.Active >= len(q.Order) {
		q.Active = 0
	}
	return q
}

func (q queue) save(t *rules.Turn) { t.Set(rules.SceneKind, t.Scene.ID, q, "initiative") }

func (q queue) active() string {
	if len(q.Order) == 0 {
		return ""
	}
	return q.Order[q.Active]
}

// move передаёт ход следующему (step 1) или предыдущему (step -1) из тех, кто ещё в сцене.
func (q *queue) move(present []string, step int) bool {
	n := len(q.Order)
	for shift := 1; shift <= n; shift++ {
		raw := q.Active + step*shift
		next := ((raw % n) + n) % n
		if !slices.Contains(present, q.Order[next]) {
			continue
		}
		if raw >= n {
			q.Round++
		} else if raw < 0 {
			q.Round = max(1, q.Round-1)
		}
		q.Active = next
		return true
	}
	return false
}

func present(scene *rules.Scene) []string {
	ids := []string{}
	for _, list := range [][]rules.Object{scene.Characters, scene.NPCs} {
		for _, o := range list {
			ids = append(ids, o.ID)
		}
	}
	return ids
}

// dexterity — прибавка к броску инициативы. У NPC характеристик обычно нет, для них ноль.
func dexterity(data map[string]any) int {
	if own, ok := rules.ParseInt(data["initiative_mod"]); ok {
		return own
	}
	if mod, ok := rules.ParseInt(rules.Map(data["stat_modifiers"])["dex"]); ok {
		return mod
	}
	if dex, ok := rules.ParseInt(rules.Map(data["stats"])["dex"]); ok {
		return modifier(dex)
	}
	return 0
}
