package core

import (
	"encoding/json"
	"testing"
)

// Ответы parse_search и credit_author из app/services/flaticon.py на тот же пример.
func TestFlaticonLikePython(t *testing.T) {
	items := `[
  {"id": 101, "images": {"64": "https:\\/\\/a\\/64.png", "128": ""}, "author": {"name": " Freepik ", "url": ""}},
  {"id": "102", "png": "https://b/1.png", "team_name": "Good Ware"},
  {"id": 103, "images": {}, "png512": "https://c/x.png", "author": {"name": ""}, "teamName": "Ёлка Studio"},
  {"id": 104},
  {"id": null, "png": "x"},
  "junk",
  {"id": 105.0, "images": {"32": "https://d/32.png"}}]`
	want := `[{"id":101,"preview_url":"https://a/64.png","author_name":"Freepik","author_url":"https://www.flaticon.com/authors/freepik"},` +
		`{"id":102,"preview_url":"https://b/1.png","author_name":"Good Ware","author_url":"https://www.flaticon.com/authors/good-ware"},` +
		`{"id":103,"preview_url":"https://c/x.png","author_name":"Ёлка Studio","author_url":"https://www.flaticon.com/authors/studio"},` +
		`{"id":105,"preview_url":"https://d/32.png","author_name":"Flaticon","author_url":"https://www.flaticon.com/ru/free-icons/"}]`
	for _, wrap := range []string{`{"items": %s}`, `{"data": %s}`} {
		var payload any
		raw := []byte(wrap[:len(wrap)-3] + items + "}")
		if err := json.Unmarshal(raw, &payload); err != nil {
			t.Fatal(err)
		}
		got, _ := json.Marshal(parseFlaticonSearch(payload))
		if string(got) != want {
			t.Errorf("%s:\n%s\nждали\n%s", wrap, got, want)
		}
	}
	for in, want := range map[string][2]string{
		"":                {"Flaticon", flaticonHome},
		"  Иван   Петров ": {"Иван Петров", flaticonHome},
		"Smashicons":      {"Smashicons", "https://www.flaticon.com/authors/smashicons"},
	} {
		if name, link := creditAuthor(in); name != want[0] || link != want[1] {
			t.Errorf("%q: %q %q", in, name, link)
		}
	}
}
