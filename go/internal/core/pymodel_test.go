package core

import (
	"encoding/json"
	"errors"
	"testing"
)

func TestPyModelLikePydantic(t *testing.T) {
	cases := []struct {
		name string
		t    pyType
		in   string
		out  string // "" — Go не берётся
	}{
		{"порядок полей и умолчания", mObserver, `{"location_id":null,"code":"abc","лишнее":1}`,
			`{"code":"abc","scene_id":null,"location_id":null}`},
		{"uuid строчными", tUUID, `"5DBDCCF5-EC70-49BF-ABE5-B302207F23BF"`, `"5dbdccf5-ec70-49bf-abe5-b302207f23bf"`},
		{"uuid без дефисов", tUUID, `"5dbdccf5ec7049bfabe5b302207f23bf"`, ""},
		{"float из целого", tFloat, `1`, `1.0`},
		{"float как есть", tFloat, `0.25`, `0.25`},
		{"float строкой", tFloat, `"1"`, ""},
		{"int из float", tInt, `1.0`, ""},
		{"bool строкой", tBool, `"true"`, ""},
		{"время Z", tTime, `"2026-12-23T19:55:34.667245Z"`, `"2026-12-23T19:55:34.667245Z"`},
		{"время +00:00", tTime, `"2026-12-23T19:55:34+00:00"`, ""},
		{"время с короткой дробью", tTime, `"2026-12-23T19:55:34.66Z"`, ""},
		{"url с путём", tURL, `"http://localhost:6602/api/media/a.png"`, `"http://localhost:6602/api/media/a.png"`},
		{"url без пути", tURL, `"http://localhost:6602"`, ""},
		{"url с портом по умолчанию", tURL, `"https://a.ru:443/x"`, ""},
		{"url заглавными", tURL, `"http://Example.com/x"`, ""},
		{"почта", tEmail, `"a.b@example.com"`, `"a.b@example.com"`},
		{"почта с именем", tEmail, `"Имя <a@example.com>"`, ""},
		{"литерал", pyLiteral{"web", "jitsi"}, `"jitsi"`, `"jitsi"`},
		{"не тот литерал", pyLiteral{"web", "jitsi"}, `"tv"`, ""},
		{"нет обязательного", mObserver, `{}`, ""},
		{"словарь с повтором", pyMapOf{tTime}, `{"a":"2026-01-01T00:00:00Z","b":"2026-01-02T00:00:00Z","a":"2026-01-03T00:00:00Z"}`,
			`{"a":"2026-01-03T00:00:00Z","b":"2026-01-02T00:00:00Z"}`},
		{"плеер по умолчанию", mAudioPlayer, `{}`,
			`{"current_entry_id":null,"playing":false,"volume":1.0,"position_sec":0.0,"position_at":null,"via":"web"}`},
	}
	for _, c := range cases {
		got, err := c.t.conv(json.RawMessage(c.in))
		if c.out == "" {
			if !errors.Is(err, errUnsure) {
				t.Errorf("%s: ждали отказа, получили %s %v", c.name, got, err)
			}
			continue
		}
		if err != nil || string(got) != c.out {
			t.Errorf("%s: %s %v, ждали %s", c.name, got, err, c.out)
		}
	}
}

func TestHidePrivateRaw(t *testing.T) {
	in := `{"user":{"email":"a@b.ru","telegram_id":5},"items":[{"description_for_master":"тайна","data":{"email":"x"}}]}`
	want := `{"user":{"email":null,"telegram_id":null},"items":[{"description_for_master":"","data":{"email":null}}]}`
	if got := string(hidePrivateRaw(json.RawMessage(in))); got != want {
		t.Fatalf("%s", got)
	}
}
