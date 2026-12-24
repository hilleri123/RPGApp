package core

import (
	"reflect"
	"testing"
)

func seedInput(t *testing.T, raw string) (map[string]any, *otree) {
	t.Helper()
	var in map[string]any
	if err := decodeNumbers([]byte(raw), &in); err != nil {
		t.Fatal(err)
	}
	tree, err := parseTree([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	return in, tree
}

// Пустые слоты закрываются по порядку JSON, а не по порядку ключей карты.
func TestSeedSlotsFollowJSONOrder(t *testing.T) {
	in, tree := seedInput(t, `{"seeds": {"z": "", "b": "есть", "a": null, "m": 0}}`)
	needed, apply, ok := consumePlan("gumshoe.terrify.roll", in, tree)
	if !ok || needed != 3 {
		t.Fatalf("%v %d", ok, needed)
	}
	if used := apply([]string{"1", "2"}); used != 2 {
		t.Fatal(used)
	}
	want := map[string]any{"z": "1", "b": "есть", "a": "2", "m": float64(0)}
	got := in["seeds"].(map[string]any)
	if got["z"] != "1" || got["a"] != "2" || got["b"] != "есть" || truthy(got["m"]) {
		t.Fatalf("%v, ждали %v", got, want)
	}
}

func TestSeedStageResolvedLikePython(t *testing.T) {
	wizard := map[string]any{"stageKey": "свой", "stageData": map[string]any{
		"wizard": map[string]any{"currentKey": "gumshoe.attack.roll"}}}
	for _, c := range []struct {
		wf   map[string]any
		data map[string]any
		want string
		ok   bool
	}{
		{map[string]any{"stageKey": "perform_move.roll"}, map[string]any{"_stageKey": "другая"}, "perform_move.roll", true},
		{wizard, map[string]any{}, "gumshoe.attack.roll", true},
		{wizard, map[string]any{"_stageKey": "gumshoe.attack.roll"}, "gumshoe.attack.roll", true},
		{wizard, map[string]any{"_stageKey": "другая"}, "", true},
		{wizard, map[string]any{"_stageKey": float64(5)}, "", false},
		{map[string]any{"stageKey": "настройка"}, map[string]any{}, "", true},
	} {
		got, ok := resolveSeedStage(c.wf, c.data)
		if got != c.want || ok != c.ok {
			t.Errorf("%v %v: %q %v", c.wf, c.data, got, ok)
		}
	}
}

func TestSeedInputClonedDeep(t *testing.T) {
	in := map[string]any{"a": map[string]any{"b": []any{map[string]any{"c": 1}}}}
	out := cloneInput(in)
	out["a"].(map[string]any)["b"].([]any)[0].(map[string]any)["c"] = 2
	if !reflect.DeepEqual(in, map[string]any{"a": map[string]any{"b": []any{map[string]any{"c": 1}}}}) {
		t.Fatal(in)
	}
}
