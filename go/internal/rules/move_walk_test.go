package rules_test

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"rpg/internal/rules"
)

// «Совершить ход» и «Заявки на изменение». Прежние правила держали в ходе много лишнего:
// по две копии черновиков, счётчики, поля стадий, до которых экран не доводит. Сверяется то,
// что читают экран, журнал и итоги игры, и то, что меняется на листах.

func pick(from map[string]any, keys ...string) map[string]any {
	out := map[string]any{}
	for _, key := range keys {
		if value, ok := from[key]; ok {
			out[key] = value
		}
	}
	return out
}

// dig — вложенный объект по пути.
func dig(from any, path ...string) map[string]any {
	for _, key := range path {
		from = rules.Map(from)[key]
	}
	return rules.Map(from)
}

func essence(turn map[string]any) map[string]any {
	entry, stage, key := dig(turn, "context", "entry"), dig(turn, "stageData"), turn["stageKey"]
	out := pick(turn, "actionKey", "stageKey", "status", "tags")
	out["entry"] = pick(entry, "actor_user_id", "actor_kind", "actor_character_id", "target_kind", "target_character_id", "target_npc_id",
		"source_npc_id", "source_npc_name", "npc_attack", "moves", "roll", "skills", "resource_bonus_total",
		"cast_spell_entry_id", "cast_spell_id", "cast_spell_title", "unprepare_cast_spell", "gm_complication")
	out["помощь"] = pick(dig(entry, "aid"), "requested", "helper_user_id", "helper_character_id", "accepted", "bonus_amount")
	out["итог"] = append([]any{}, rules.List(dig(entry, "resolve")["log_lines"])...)
	effects := []any{}
	for _, effect := range rules.List(dig(entry, "resolve")["effects"]) {
		effects = append(effects, pick(rules.Map(effect), "kind", "payload", "applied", "text"))
	}
	out["косяк"] = effects
	if key == "perform_move.setup" {
		out["entry"] = pick(entry, "actor_user_id", "actor_kind", "actor_character_id", "target_kind", "moves", "roll", "skills")
		return out
	}
	out["экран"] = pick(stage, "preparedSpells", "sceneContextTags")
	out["шаги"] = pick(dig(stage, "wizard"), "phase", "steps", "currentKey", "furthestKey", "frozenThrough", "rollFrozen")
	out["выбор"] = pick(dig(stage, "stages", "perform_move.declare"),
		"move_ids", "move_id", "stat_id", "local_bonus", "consume_bonus_ids", "cast_spell_entry_id", "cast_spell_id", "cast_spell_title")
	out["помощник"] = dig(stage, "stages", "perform_move.aid")
	if key != "perform_move.pre_roll" {
		out["над кубиками"] = stage["rollSpec"]
		lines := []any{}
		for _, item := range rules.List(dig(stage, "stages", "perform_move.change_manifest")["lines"]) {
			line := rules.Map(item)
			delete(dig(line, "payload"), "flat_bonus")
			delete(dig(line, "payload"), "allocations")
			lines = append(lines, line)
		}
		out["заявка"] = lines
		options := []any{}
		for _, option := range rules.List(stage["damageQuickOptions"]) {
			if rules.Map(option)["kind"] != "npc_attack" {
				options = append(options, option)
			}
		}
		out["кубики"] = options
	}
	return out
}

// sheetEssence — то, что может поменять ход. Прежние правила заодно дописывали в лист умолчания.
func sheetEssence(sheet map[string]any) map[string]any {
	data := dig(sheet, "data")
	out := pick(data, "hp", "hp_current", "debilities", "stat_modifiers", "initiative")
	out["tags"] = sheet["tags"]
	sums := map[string]any{}
	for _, item := range rules.List(dig(data, "state")["resources"]) {
		raw := rules.Map(item)
		if spec, n := rules.Text(raw["spec_id"]), rules.Int(raw["amount"]); n != 0 {
			sums[spec] = float64(rules.Int(sums[spec]) + n)
		}
	}
	out["ресурсы"] = sums
	ready := map[string]any{}
	for _, item := range rules.List(dig(data, "spellcasting")["spells"]) {
		ready[rules.Text(rules.Map(item)["id"])] = rules.Map(item)["prepared"]
	}
	out["заклинания"] = ready
	return out
}

func TestMovesOfDungeonWorld(t *testing.T) {
	compared, fixedSteps := 0, 0
	isFixed := func() bool { fixedSteps++; return true }
	replay(t, "dungeon_world_moves.json.gz", func(w *walk, step *walkStep, was, now map[string]any) bool {
		// Единственную подходящую характеристику правила подставляют сами, а не просят выбрать.
		if was["ok"] == false && now["ok"] == true && strings.HasPrefix(step.Issues[0].Message, "stat_id required") {
			return isFixed()
		}
		if was["ok"] != true || now["ok"] != true {
			return false
		}
		compared++
		// Новых ходов в списке может быть больше: прежде в нём не было взятых на 6–10 уровне и чужих.
		offered := map[string]any{}
		for _, move := range rules.List(dig(now, "ход", "stageData")["moves"]) {
			offered[rules.Text(rules.Map(move)["id"])] = move
		}
		for _, move := range rules.List(dig(was, "ход", "stageData")["moves"]) {
			if fresh := offered[rules.Text(rules.Map(move)["id"])]; !reflect.DeepEqual(move, fresh) {
				t.Errorf("%s: ход отличается:\n%v", w.Name, strings.Join(diff("", move, fresh), "\n"))
			}
		}
		for _, side := range []map[string]any{was, now} {
			side["ход"] = essence(dig(side, "ход"))
			seen := rules.IDs(side["виден"])
			slices.Sort(seen)
			side["виден"] = strings.Join(seen, " ")
			for id := range step.After {
				sheet := dig(side, "лист "+id)
				if sheet == nil {
					sheet = plain(t, sheetOf(w.Scene, id))
				}
				side["лист "+id] = sheet
			}
			for key, sheet := range side {
				if strings.HasPrefix(key, "лист ") {
					side[key] = sheetEssence(rules.Map(sheet))
				}
			}
		}

		// Бросок урона теперь виден в журнале.
		if step.Input["commit_roll"] != nil {
			now["журнал"] = was["журнал"]
		}

		a, b := dig(was, "ход"), dig(now, "ход")
		if b["выбор"] == nil {
			return false
		}
		before, after := dig(a, "entry", "roll"), dig(b, "entry", "roll")
		// Игрок снимает свою заявку, пока мастер её не подтвердил: прежде кнопка не действовала.
		old := rules.List(a["заявка"])
		for i, line := range rules.List(b["заявка"]) {
			if i < len(old) && rules.Map(old[i])["status"] == "pending" && rules.Map(line)["status"] == "skipped" {
				return isFixed()
			}
		}
		// Пока ход или характеристика не выбраны, в броске лежало выбранное раньше.
		if len(rules.List(dig(b, "entry")["moves"])) == 0 {
			for _, key := range []string{"required", "local_bonus"} {
				before[key] = after[key]
			}
		}
		if after["stat_id"] == "" {
			for _, key := range []string{"stat_id", "stat_value", "base_modifier"} {
				before[key] = after[key]
			}
			for _, side := range []map[string]any{a, b} {
				if draft := dig(side, "выбор"); len(draft) > 0 {
					draft["stat_id"] = ""
				}
			}
		}
		// Характеристика к ходу без броска ничего не меняет, и к выбору хода это не возвращает.
		if step.Input["stat_id"] != nil && step.Input["move_ids"] == nil && after["required"] == false && !reflect.DeepEqual(a["шаги"], b["шаги"]) {
			return isFixed()
		}
		// После броска прибавки остаются такими, с какими бросали, а не пересчитываются по листу.
		if rules.Text(after["outcome"]) != "" || len(rules.List(after["dice"])) > 0 {
			before["base_modifier"], before["stat_value"] = after["base_modifier"], after["stat_value"]
			dig(a, "entry")["resource_bonus_total"] = dig(b, "entry")["resource_bonus_total"]
		}
		// Forward и ongoing теперь видны над кубиками и меняют исход, а не только сумму.
		if spec := dig(b, "над кубиками"); spec != nil {
			spec["modifiers"] = slices.DeleteFunc(rules.List(spec["modifiers"]), func(m any) bool { return rules.Map(m)["id"] == "resources" })
		}
		if rules.Text(step.Input["_stageKey"]) == "perform_move.roll" && before["outcome"] != after["outcome"] && dig(b, "entry")["resource_bonus_total"] != 0. {
			return isFixed()
		}
		// Бросок, который дал ровно ноль («к10−1» с единицей), при завершении считался заново без прибавки.
		for _, line := range rules.List(b["заявка"]) {
			if p := dig(line, "payload"); p["total_raw"] == 0. && len(rules.List(p["dice"])) > 0 && b["status"] == "completed" {
				return isFixed()
			}
		}
		// Ход оставался виден тому, чью строку урона уже удалили.
		if seen := strings.Fields(now["виден"].(string)); len(seen) < len(strings.Fields(was["виден"].(string))) && b["заявка"] != nil {
			was["виден"] = now["виден"]
		}
		// Последний тег прежде не снимался: вылеченный NPC оставался мёртвым.
		for key, sheet := range now {
			if s := rules.Map(sheet); strings.HasPrefix(key, "лист ") && len(rules.List(s["tags"])) == 0 && rules.Int(s["hp_current"]) > 0 {
				dig(was, key)["tags"] = s["tags"]
			}
		}
		return false
	})
	t.Logf("сверено шагов: %d, намеренно иных: %d", compared, fixedSteps)
}
