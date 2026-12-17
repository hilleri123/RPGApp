package dungeonworld

import (
	"fmt"
	"slices"

	"rpg/internal/rules"
)

// InitiativeTurn — «Очередь ходов»: дальше, назад, к участнику или конец боя.
// Обычно ход передаётся сам, когда действующий персонаж закончил свой.
type InitiativeTurn struct{}

func (InitiativeTurn) Key() string { return "initiative_turn" }

func (InitiativeTurn) Visible(t *rules.Turn) []string { return []string{t.Participants.GM} }

func (InitiativeTurn) Start(t *rules.Turn) error {
	if !t.IsGM() {
		return rules.Refuse("", "Очередью ходов управляет только мастер")
	}
	if !queueAllowed(&t.Scene) {
		return rules.Refuse("", noQueueHere)
	}
	q := queueOf(&t.Scene)
	if len(q.Order) == 0 {
		return rules.Refuse("", "Инициатива в сцене не брошена")
	}
	t.Begin("initiative.turn", map[string]any{"scene_id": t.Scene.ID})
	t.Stage("initiative", map[string]any{
		"order": q.Order, "values": q.Values, "active_index": q.Active, "round": q.Round, "names": names(&t.Scene),
	})
	return nil
}

func (InitiativeTurn) Patch(*rules.Turn) error { return nil }

func (InitiativeTurn) Submit(t *rules.Turn) error {
	if !t.IsGM() {
		return rules.Refuse("", "Очередью ходов управляет только мастер")
	}
	q, who := queueOf(&t.Scene), names(&t.Scene)
	name := func(id string) string {
		if who[id] == "" {
			return "?"
		}
		return who[id]
	}
	moved, text := true, ""
	// Общая кнопка окна присылает пустой ответ: это «дальше».
	switch op := rules.Text(t.Input["op"]); op {
	case "", "next", "prev":
		step := 1
		if op == "prev" {
			step = -1
		}
		if moved = q.move(present(&t.Scene), step); moved {
			text = fmt.Sprintf("Ход: %s (раунд %d)", name(q.active()), q.Round)
		}
	case "set":
		id := rules.Text(t.Input["entity_id"])
		i := slices.Index(q.Order, id)
		moved, text = i >= 0, "Ход передан: "+name(id)
		q.Active = max(i, 0)
	case "end":
		q, text = queue{Order: []string{}, Values: map[string]int{}, Round: 1}, "Очередь ходов завершена"
	default:
		return rules.Refuse("", "Неизвестная операция")
	}
	if !moved {
		return rules.Refuse("", "Некого делать активным")
	}
	q.save(t)
	t.Log(text, "initiative")
	t.Finish("completed")
	return nil
}

func names(scene *rules.Scene) map[string]string {
	out := map[string]string{}
	for _, list := range [][]rules.Object{scene.Characters, scene.NPCs} {
		for _, o := range list {
			out[o.ID] = o.Name
		}
	}
	return out
}
