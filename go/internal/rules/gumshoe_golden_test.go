package rules_test

import (
	"bytes"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"rpg/internal/rules"
	"rpg/internal/rules/common"
)

// bare убирает пустое: прежние правила писали null там, где новые пишут "" или [], экрану это одно и то же.
func bare(value any) any {
	switch v := value.(type) {
	case map[string]any:
		for key, item := range v {
			if item = bare(item); item == nil {
				delete(v, key)
			} else {
				v[key] = item
			}
		}
		if len(v) == 0 {
			return nil
		}
	case []any:
		for i := range v {
			v[i] = bare(v[i])
		}
		if len(v) == 0 {
			return nil
		}
	case string:
		if v == "" {
			return nil
		}
	}
	return value
}

// returned — навыки, вернувшиеся в игру «с заданиями»: на них держатся старые препятствия и NPC.
var returned = []string{"archaeology", "research", "history", "military_history", "cryptography", "inspiration", "infiltration", "surveillance"}

// withoutReturned убирает их из справочников ответа: прежде их там не было.
func withoutReturned(value any) any {
	switch v := value.(type) {
	case map[string]any:
		for key := range v {
			v[key] = withoutReturned(v[key])
		}
	case []any:
		v = slices.DeleteFunc(v, func(item any) bool {
			skill := rules.Map(item)
			return skill["group"] != nil && slices.Contains(returned, rules.Text(skill["id"]))
		})
		for i := range v {
			v[i] = withoutReturned(v[i])
		}
		return v
	}
	return value
}

// Отличия от прежних ответов — только намеренные, и каждое названо.
func TestMovesOfGumshoe(t *testing.T) {
	replay(t, "gumshoe_moves.json.gz", func(w *walk, step *walkStep, was, now map[string]any) bool {
		bare(was)
		bare(now)
		if w.System == "gumshoe_with_tasks" {
			withoutReturned(now)
		}
		before, after := dig(was, "ход", "context"), dig(now, "ход", "context")
		a, b := dig(before, "entry"), dig(after, "entry")
		if a == nil {
			delete(after, "entry") // пустая запись вместо null, пока мастер не выбрал участников
		}
		// Кость испуга прежде была числом, а список у всех прочих бросков: её картинка не показывалась.
		for _, context := range []map[string]any{before, dig(step.Workflow, "context")} {
			for _, target := range rules.List(context["targets"]) {
				if target := target.(map[string]any); target["dice"] != nil {
					target["dice"] = []any{target["dice"]}
				}
			}
		}
		if step.OK && now["ok"] == false {
			// Прежде проходило: чужой ход, чужой персонаж, больше очков, чем осталось, бросок без рисунка.
			return slices.ContainsFunc([]string{
				"чужая атака", "чужое задание", "просит игрок", "бросаете не вы", "Решает игрок", "осталось", "столько очков нет", "Нарисуйте бросок",
			}, func(reason string) bool { return strings.Contains(fmt.Sprint(now["отказ"]), reason) })
		}
		// Списание с поля, которого у персонажа нет: прежде там появлялся ноль.
		for key, answer := range was {
			if skills := dig(answer, "data", "skills"); strings.HasPrefix(key, "лист ") {
				fresh := dig(now[key], "data", "skills")
				maps.DeleteFunc(skills, func(id string, n any) bool { return rules.Int(n) == 0 && fresh[id] == nil })
			}
		}
		switch w.Action {
		case "gumshoe.attack":
			delete(after, "attack_skills") // экран показывает очки нужного навыка
			delete(b, "attackerCharacterName")
			delete(now, "журнал") // броски теперь видны в журнале
			for _, entry := range []map[string]any{a, b} {
				delete(entry, "canvas_seed")
				delete(entry, "damage_seed")
			}
			if who := b["attackerNpcId"]; who != nil {
				delete(now, fmt.Sprintf("лист %v", who)) // NPC теперь тоже тратит очки навыка
				if who == b["targetNpcId"] {
					return true
				}
			} else if b["attackerCharacterId"] == b["targetCharacterId"] {
				return true // ударил сам себя: урон затирал списание очков
			}
			if hurt := fmt.Sprintf("лист %v", b["targetNpcId"]); b["result_hit"] == false && was[hurt] != nil {
				// Промах по NPC без здоровья добивал его.
				if tags := rules.Map(now[hurt])["tags"]; tags != nil {
					rules.Map(was[hurt])["tags"] = tags
				} else {
					delete(rules.Map(was[hurt]), "tags")
				}
			}
		case "gumshoe.contest":
			// Прежде состязание не кончалось ничьей, а за персонажа без игрока никто не мог бросить.
			if !step.OK && now["ok"] == true {
				message := step.Issues[0].Message
				return strings.Contains(message, "final_winner") || strings.Contains(message, "not a participant")
			}
			if sides := []map[string]any{dig(b, "side_a"), dig(b, "side_b")}; sides[0]["characterId"] != nil && sides[0]["characterId"] == sides[1]["characterId"] {
				return true // состязался сам с собой: очки второй стороны не списывались
			}
			if first := dig(b, "side_a"); first["characterId"] != nil && first["userId"] == nil && dig(now, "ход")["stageKey"] == "gumshoe.contest.spend" {
				return true // мастер сначала решает за персонажа без игрока, прежде его пропускали
			}
			// Рисунки остаются в ходе: по ним итоги игры узнают время броска.
			for _, sides := range append(rules.List(b["rounds"]), b) {
				for _, key := range []string{"side_a", "side_b"} {
					delete(dig(sides, key), "canvas_seed")
				}
			}
			for _, sides := range append(rules.List(a["rounds"]), a) {
				for _, key := range []string{"side_a", "side_b"} {
					delete(dig(sides, key), "canvas_seed")
				}
			}
			delete(now, "журнал") // раунд теперь виден в журнале
		case "gumshoe.investigate_obstacle":
			// Содержание улик игроку до покупки не показываем.
			for _, c := range rules.List(dig(before, "obstacle")["spends"]) {
				delete(c.(map[string]any), "info")
				delete(c.(map[string]any), "id")
				delete(c.(map[string]any), "purchased_by")
			}
			if id := dig(step.Workflow, "context", "entry")["obstacle_id"]; id != nil {
				delete(now, fmt.Sprintf("лист %v", id)) // теперь в препятствии видно, кто купил улику
			}
			delete(dig(after, "obstacle"), "name")
			delete(dig(after, "obstacle"), "skill_titles")
			for _, turn := range []map[string]any{dig(was, "ход"), step.Workflow} {
				if turn != nil {
					turn["tags"] = []any{"hidden"} // прежде тег копился с каждой покупкой
				}
			}
		case "gumshoe.npc_dialog":
			if a != nil {
				a["player_user_ids"] = b["player_user_ids"] // игрок двух персонажей записывался дважды
			}
			// За персонажа без игрока решает мастер: прежде разговор на нём вставал.
			records := rules.List(b["spend_records"])
			if step.Input["action"] == "request_spend" && len(records) > 0 && dig(now, "ход")["stageKey"] == "gumshoe.npc_dialog.dialog_loop" {
				last := rules.Map(records[len(records)-1])
				return !bytes.Contains(w.Links, []byte(last["character_id"].(string)))
			}
		case "gumshoe.terrify":
			delete(now, "журнал")
			// Порог теперь можно задать, и ровно порог — успех.
			context := dig(now, "ход", "context")
			delete(context, "threshold")
			for _, target := range rules.List(context["targets"]) {
				if rules.Map(target)["total"] == 4. {
					return true
				}
			}
		case "gumshoe.task_bonus":
			for _, answer := range []map[string]any{was, now} {
				for key := range answer {
					for _, bonus := range rules.List(dig(answer, key, "data")["bonuses"]) {
						delete(bonus.(map[string]any), "confirmed_at")
					}
				}
			}
		}
		return false
	})
}

func freeRoll(t *testing.T) map[string]any {
	offer, _ := common.FreeRoll{}.Offer(nil)
	return plain(t, map[string]any{
		"key": common.FreeRoll{}.Key(), "title": offer.Title, "description": offer.Description, "roles": []string{"player", "gm"},
	})
}

// Карточки, кнопки ходов и справочники — такие же, как отвечали прежние правила, кроме названных отличий.
func TestCardsOfGumshoe(t *testing.T) {
	b := book()
	for i, c := range oldCards(t, "gumshoe_cards.json.gz") {
		t.Run(fmt.Sprintf("%s-%s-%s-%d", c.System, c.Kind, c.Entity, i), func(t *testing.T) {
			switch c.Kind {
			case "dump.html":
				return // вид блоков в PDF новый, его проверяет TestPrintGumshoe
			case "actions":
				var scene rules.Scene
				_ = rules.Decode(c.Payload, &scene)
				got, err := b.Offered(c.System, &scene)
				if err != nil {
					t.Fatal(err)
				}
				was, now := offersOf(plain(t, c.Was)), offersOf(plain(t, got))
				delete(was, "initiator") // этой ролью ядро не пользуется
				delete(now, "initiator")
				for role, offers := range was {
					// Прежде кнопки видели и те, кому ход начать нельзя, а свободного броска не было.
					was[role] = append(slices.DeleteFunc(rules.List(offers), func(offer any) bool {
						return !slices.Contains(rules.IDs(rules.Map(offer)["roles"]), role)
					}), freeRoll(t))
				}
				if d := diff("", was, now); len(d) > 0 {
					t.Errorf("%s", strings.Join(d[:min(len(d), 12)], "\n"))
				}
				return
			}
			got, err := b.Card(rules.Card{System: c.System, Entity: c.Entity, Kind: c.Kind, Data: dig(c.Payload, "data"), Tags: rules.IDs(c.Payload["tags"]), Context: c.Context})
			if err != nil {
				t.Fatal(err)
			}
			was, now := plain(t, c.Was), plain(t, got)
			if c.System == "gumshoe_with_tasks" {
				withoutReturned(now)
			}
			if c.Kind != "validate" {
				bare(was)
				bare(now)
				if d := diff("", was, now); len(d) > 0 {
					t.Errorf("%s", strings.Join(d[:min(len(d), 12)], "\n"))
				}
				return
			}
			if was["упал"] != nil {
				return
			}
			before, after := dig(was, "result", "data"), dig(now, "result", "data")
			switch c.Entity {
			case "wallet":
				return // числа в кошельке приводит само ядро
			case "character":
				delete(before, "skill_points") // считается при каждом сохранении: прежде половина игр его теряла
				delete(after, "skill_points")
			case "obstacle":
				for i, item := range rules.List(dig(c.Payload, "data")["spends"]) {
					if rules.Map(item)["id"] == nil && after["spends"] != nil {
						delete(rules.Map(rules.List(before["spends"])[i]), "id") // без id улика получает случайный
						delete(rules.Map(rules.List(after["spends"])[i]), "id")
					}
				}
				for _, answer := range []map[string]any{was, now} {
					tags := rules.List(dig(answer, "result")["tags"])
					slices.SortFunc(tags, func(a, b any) int { return strings.Compare(a.(string), b.(string)) })
				}
				// Ни один навык расследования прежде не проходил проверку, а улика с негодным id не давала сохранить карточку.
				if was["ok"] == false && now["ok"] == true {
					for _, issue := range rules.List(was["issues"]) {
						if text := fmt.Sprint(issue); !strings.Contains(text, "Not an investigative skill") && !strings.Contains(text, "valid UUID") {
							t.Errorf("прошло и это: %s", text)
						}
					}
					return
				}
			}
			if was["ok"] != now["ok"] {
				t.Fatalf("ok: было %v, стало %v\n%v\n%v", was["ok"], now["ok"], was["issues"], now["issues"])
			}
			if d := diff("", was["result"], now["result"]); len(d) > 0 {
				t.Errorf("%s", strings.Join(d[:min(len(d), 12)], "\n"))
			}
		})
	}
}
