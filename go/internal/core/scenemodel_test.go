package core

import (
	"encoding/json"
	"os"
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
		Body map[string]any  `json:"body"`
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
		delete(got, "_position")
		if !sameJSON(got, c.Body) {
			a, _ := json.MarshalIndent(got, "", " ")
			b, _ := json.MarshalIndent(c.Body, "", " ")
			t.Errorf("%d:\nGo %s\nPython %s", i, a, b)
		}
	}
}
