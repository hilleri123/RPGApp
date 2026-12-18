package rules_test

import (
	"cmp"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"rpg/internal/rules"
)

// Партии, сыгранные на прежних правилах: случайные герои, случайные шаги, в том числе невозможные.
// Новые правила получают то же самое и обязаны прийти туда же: тот же экран, тот же журнал, те же листы.

type walk struct {
	Name    string          `json:"name"`
	System  string          `json:"system"` // пусто — Dungeon World
	Action  string          `json:"action"`
	Scene   map[string]any  `json:"scene"`
	Players json.RawMessage `json:"players"`
	Links   json.RawMessage `json:"links"`
	Steps   []walkStep      `json:"steps"`
}

type walkStep struct {
	Actor    string           `json:"actor"`
	Kind     string           `json:"kind"`
	Input    map[string]any   `json:"input"`
	Crash    string           `json:"crash"`
	OK       bool             `json:"ok"`
	Issues   []rules.Issue    `json:"issues"`
	Workflow map[string]any   `json:"workflow"`
	Visible  []string         `json:"visible"`
	Logs     []map[string]any `json:"logs"`
	Lines    []map[string]any `json:"lines"`
	CanClose bool             `json:"can_close"`
	// After — листы, которые изменил шаг.
	After map[string]map[string]any `json:"after"`
}

// fixed отмечает места, где прежние правила ошибались. Поправляет прежний ответ или говорит true:
// шаг отличается намеренно целиком.
type fixed func(w *walk, step *walkStep, was, now map[string]any) bool

func replay(t *testing.T, file string, isFixed fixed) {
	raw, err := os.Open("testdata/" + file)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	unzip, err := gzip.NewReader(raw)
	if err != nil {
		t.Fatal(err)
	}
	var packed struct {
		Shared []any `json:"shared"`
		Walks  any   `json:"walks"`
	}
	if err := json.NewDecoder(unzip).Decode(&packed); err != nil {
		t.Fatal(err)
	}
	var walks []walk
	if err := rules.Decode(unpack(packed.Walks, packed.Shared), &walks); err != nil {
		t.Fatal(err)
	}
	if len(walks) == 0 {
		t.Fatal("партий нет")
	}
	book := book()
	for _, w := range walks {
		t.Run(w.Name, func(t *testing.T) {
			var workflow map[string]any
			initiator := ""
			for i := range w.Steps {
				step := &w.Steps[i]
				if step.Kind == "start" {
					workflow, initiator = nil, step.Actor
				}
				got := play(t, book, &w, step, workflow, initiator)
				sheets := step.After
				if step.Crash == "" {
					compare(t, &w, step, i, got, isFixed)
				}
				for id, sheet := range sheets {
					maps.Copy(sheetOf(w.Scene, id), sheet)
				}
				if step.OK {
					workflow = step.Workflow
				}
				if t.Failed() {
					return
				}
			}
		})
	}
}

// unpack возвращает на место повторы: в файле каждый лежит один раз, а вместо него стоит {"$": номер}.
func unpack(value any, shared []any) any {
	switch v := value.(type) {
	case map[string]any:
		if at, ok := v["$"]; ok && len(v) == 1 {
			return unpack(shared[rules.Int(at)], shared)
		}
		out := make(map[string]any, len(v))
		for key, item := range v {
			out[key] = unpack(item, shared)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = unpack(item, shared)
		}
		return out
	}
	return value
}

func play(t *testing.T, book *rules.Book, w *walk, step *walkStep, workflow map[string]any, initiator string) rules.Response {
	t.Helper()
	var request rules.Request
	err := rules.Decode(map[string]any{
		"system": cmp.Or(w.System, "dungeon_world"), "kind": step.Kind, "actionKey": w.Action, "actorUserId": step.Actor,
		"participants": map[string]any{"gmUserId": master, "initiatorUserId": initiator},
		"scene":        w.Scene, "players": w.Players, "links": w.Links, "workflow": workflow, "input": step.Input,
	}, &request)
	if err != nil {
		t.Fatal(err)
	}
	request.Rolls = map[string]rules.Roll{}
	for range 5 {
		raw, _ := json.Marshal(request)
		var once rules.Request
		if err := rules.Decode(json.RawMessage(raw), &once); err != nil {
			t.Fatal(err)
		}
		got, err := book.Run(once)
		if err != nil {
			t.Fatalf("шаг упал: %v", err)
		}
		if len(got.Need) == 0 {
			return got
		}
		for _, ask := range got.Need {
			request.Rolls[ask.ID] = throw(ask)
		}
	}
	t.Fatal("правила без конца просят броски")
	return rules.Response{}
}

const master = "00000000-0000-0000-0000-00000000000a"

func compare(t *testing.T, w *walk, step *walkStep, i int, got rules.Response, isFixed fixed) {
	t.Helper()
	was := map[string]any{"ok": step.OK, "issues": len(step.Issues) > 0}
	now := map[string]any{"ok": got.OK, "issues": len(got.Issues) > 0}
	if step.OK {
		was["ход"], was["виден"], was["журнал"], was["летопись"], was["закрыть"] = step.Workflow, step.Visible, step.Logs, step.Lines, step.CanClose
	}
	if got.OK {
		logs, lines := got.LogEvents, []any{}
		now["ход"], now["виден"], now["закрыть"] = got.Workflow, got.ParticipantIDs, got.CanClose
		scene := plain(t, w.Scene)
		for _, op := range got.Operations {
			op := plain(t, op)
			if op["op"] == "chronicle.add" {
				lines = append(lines, op["line"])
			} else if err := apply(scene, op); err != nil {
				t.Errorf("шаг %d: %v: %v", i, op, err)
			}
		}
		now["журнал"], now["летопись"] = logs, lines
		for id := range step.After {
			was["лист "+id] = step.After[id]
		}
		eachSheet(scene, func(id string, sheet map[string]any) {
			only := func(s map[string]any) map[string]any {
				return plain(t, map[string]any{"data": s["data"], "tags": s["tags"]})
			}
			if _, changed := step.After[id]; changed || !reflect.DeepEqual(only(sheet), only(sheetOf(w.Scene, id))) {
				now["лист "+id] = only(sheet)
			}
		})
	}
	was, now = plain(t, was), plain(t, now)
	if !got.OK && step.OK {
		now["отказ"] = got.Issues[0].Message
	}
	// Журналу ход приписывает ядро.
	for _, line := range rules.List(was["журнал"]) {
		delete(line.(map[string]any), "action_key")
	}
	if isFixed(w, step, was, now) || reflect.DeepEqual(was, now) {
		return
	}
	input, _ := json.Marshal(step.Input)
	t.Errorf("шаг %d (%s от %s, вход %.600s)\nотказ: было %v, стало %v\n%s", i, step.Kind, step.Actor[35:], input,
		step.Issues, got.Issues, strings.Join(diff("", was, now), "\n"))
}

// diff — чем различаются два значения JSON.
func diff(path string, was, now any) (out []string) {
	a, okA := was.(map[string]any)
	b, okB := now.(map[string]any)
	if okA && okB {
		keys := slices.Collect(maps.Keys(a))
		for key := range b {
			if _, ok := a[key]; !ok {
				keys = append(keys, key)
			}
		}
		slices.Sort(keys)
		for _, key := range keys {
			if !reflect.DeepEqual(a[key], b[key]) {
				out = append(out, diff(path+"."+key, a[key], b[key])...)
			}
		}
		return out
	}
	la, okA := was.([]any)
	lb, okB := now.([]any)
	if okA && okB && len(la) == len(lb) {
		for i := range la {
			if !reflect.DeepEqual(la[i], lb[i]) {
				out = append(out, diff(fmt.Sprintf("%s[%d]", path, i), la[i], lb[i])...)
			}
		}
		return out
	}
	short := func(v any) string {
		raw, _ := json.Marshal(v)
		return fmt.Sprintf("%.500s", raw)
	}
	return []string{fmt.Sprintf("%s: было %s, стало %s", path, short(was), short(now))}
}

func plain(t *testing.T, value any) (out map[string]any) {
	t.Helper()
	raw, err := json.Marshal(value)
	if err == nil {
		err = json.Unmarshal(raw, &out)
	}
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func eachSheet(scene map[string]any, visit func(string, map[string]any)) {
	visit(scene["id"].(string), scene)
	for _, list := range []string{"characters", "npcs", "items", "obstacles"} {
		for _, item := range rules.List(scene[list]) {
			sheet := item.(map[string]any)
			visit(sheet["id"].(string), sheet)
		}
	}
}

func sheetOf(scene map[string]any, id string) (found map[string]any) {
	eachSheet(scene, func(other string, sheet map[string]any) {
		if other == id {
			found = sheet
		}
	})
	return found
}

// apply — операции так, как их выполняет ядро.
func apply(scene, op map[string]any) error {
	sheet := sheetOf(scene, fmt.Sprint(op["id"]))
	if sheet == nil {
		return fmt.Errorf("нет объекта")
	}
	tags := rules.IDs(sheet["tags"])
	list := func(tags []string) []any {
		out := []any{}
		for _, tag := range tags {
			out = append(out, tag)
		}
		return out
	}
	switch op["op"] {
	case "data.set", "data.add", "data.unset":
		node, path := sheet["data"].(map[string]any), rules.List(op["path"])
		for _, key := range path[:len(path)-1] {
			inner, ok := node[key.(string)].(map[string]any)
			if !ok && node[key.(string)] != nil {
				return fmt.Errorf("путь через %T", node[key.(string)])
			} else if !ok {
				inner = map[string]any{}
				node[key.(string)] = inner
			}
			node = inner
		}
		last := path[len(path)-1].(string)
		switch op["op"] {
		case "data.set":
			node[last] = op["value"]
		case "data.add":
			node[last] = float64(rules.Int(node[last]) + rules.Int(op["by"]))
		case "data.unset":
			delete(node, last)
		}
	case "tags.set":
		sheet["tags"] = op["tags"]
	case "tags.add":
		sheet["tags"] = list(rules.Uniq(append(tags, rules.IDs(op["tags"])...)...))
	case "tags.remove":
		sheet["tags"] = list(slices.DeleteFunc(tags, func(tag string) bool { return slices.Contains(rules.IDs(op["tags"]), tag) }))
	default:
		return fmt.Errorf("неизвестная операция")
	}
	return nil
}

func TestSmallTurnsOfDungeonWorld(t *testing.T) {
	replay(t, "dungeon_world_small.json.gz", func(w *walk, step *walkStep, was, now map[string]any) bool {
		for key, value := range was {
			id, sheet := strings.CutPrefix(key, "лист ")
			data := rules.Map(rules.Map(value)["data"])
			// В очереди копились итоги тех, кого в ней уже нет.
			if queue := rules.Map(data["initiative"]); sheet && queue != nil {
				maps.DeleteFunc(queue["values"].(map[string]any), func(id string, _ any) bool {
					return !slices.Contains(rules.IDs(queue["order"]), id)
				})
			}
			// Новый уровень снимал штраф за травмы, хотя травма оставалась.
			if fresh := rules.Map(rules.Map(now["лист "+id])["data"]); sheet && w.Action == "level_up" && len(rules.IDs(data["debilities"])) > 0 {
				data["stat_modifiers"] = fresh["stat_modifiers"]
			}
		}
		// Черновик заклинаний мог поправить кто угодно за столом.
		return w.Action == "prepare_spells" && step.Kind == "patch" && step.Actor != master &&
			now["ok"] == false && step.Actor != rules.Map(step.Workflow["context"])["entry"].(map[string]any)["player_user_id"]
	})
}
