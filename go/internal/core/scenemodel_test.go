package core

import (
	"bytes"
	"encoding/json"
	"os"
	"reflect"
	"testing"
)

// Тела сцен, как их пишет Python: SceneInner.model_validate, sync_scene_projection,
// normalize_scene_body (testdata/scene_bodies.json снят с ядра на Python).
func TestSceneBodiesLikePython(t *testing.T) {
	raw, err := os.ReadFile("testdata/scene_bodies.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Raw  json.RawMessage `json:"raw"`
		Body json.RawMessage `json:"body"`
	}
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	for i, c := range cases {
		sc, err := parseScene(c.Raw)
		if err != nil {
			t.Fatalf("%d: %v", i, err)
		}
		sc.syncProjection()
		got, err := sceneBody(sc, 0)
		if err != nil {
			t.Fatal(err)
		}
		text, _ := json.Marshal(got.without("_position"))
		// Порядок ключей тоже как у Python: тела пишутся строкой, клиент обходит словари по порядку.
		if !reflect.DeepEqual(orderedTree(t, text), orderedTree(t, c.Body)) {
			t.Errorf("%d:\nGo %s\nPython %s", i, text, c.Body)
		}
	}
}

// orderedTree — JSON с порядком ключей: объект — список пар, числа — float64.
func orderedTree(t *testing.T, raw []byte) any {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var walk func() any
	walk = func() any {
		tok, err := dec.Token()
		if err != nil {
			t.Fatal(err)
		}
		switch v := tok.(type) {
		case json.Delim:
			if v == '[' {
				out := []any{}
				for dec.More() {
					out = append(out, walk())
				}
				_, _ = dec.Token()
				return out
			}
			out := [][2]any{}
			for dec.More() {
				key, _ := dec.Token()
				out = append(out, [2]any{key, walk()})
			}
			_, _ = dec.Token()
			return out
		case json.Number:
			f, _ := v.Float64()
			return f
		}
		return tok
	}
	return walk()
}
