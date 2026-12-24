package core

import (
	"encoding/json"
	"testing"
)

func TestHeroesByIDSortsOnlyCharacters(t *testing.T) {
	raw := []byte(`{"characters":[{"id":"b"},{"id":"a"}],"scenes":[{"id":"z"},{"id":"y"}]}`)
	var got map[string][]map[string]string
	if err := json.Unmarshal(heroesByID(raw), &got); err != nil {
		t.Fatal(err)
	}
	if got["characters"][0]["id"] != "a" || got["scenes"][0]["id"] != "z" {
		t.Fatalf("%v", got)
	}
	if heroesByID(nil) != nil {
		t.Fatal("nil")
	}
}
