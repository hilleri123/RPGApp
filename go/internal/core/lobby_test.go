package core

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestPyStampKeepsZoneLikePydantic(t *testing.T) {
	for in, want := range map[string]string{
		`"2026-12-22T10:00:00.123456Z"`: `"2026-12-22T10:00:00.123456Z"`,
		`"2026-12-22T10:00:00+00:00"`:   `"2026-12-22T10:00:00Z"`,
		`"2026-12-22T10:00:00.5+03:00"`: `"2026-12-22T10:00:00.500000+03:00"`,
		`"2026-12-22T10:00:00.000100"`:  `"2026-12-22T10:00:00.000100"`,
		`"2026-12-22T10:00:00"`:         `"2026-12-22T10:00:00"`,
	} {
		var p pyStamp
		if err := json.Unmarshal([]byte(in), &p); err != nil {
			t.Fatalf("%s: %v", in, err)
		}
		got, _ := json.Marshal(p)
		if string(got) != want {
			t.Errorf("%s: got %s, want %s", in, got, want)
		}
	}
}

func lobbyFixture(extra string) ordered {
	master := uuid.NewString()
	text := `{"name":"Вечер","max_players":4,"id":"` + uuid.NewString() + `","master":{"id":"` + master + `","full_name":"М"}` + extra + `}`
	return parseOrdered(&text)
}

func TestLobbyPayloadFillsDefaultsInModelOrder(t *testing.T) {
	doc := lobbyFixture(`,"players":[{"id":"` + uuid.NewString() + `","name":"И","user":{"id":"` + uuid.NewString() +
		`"},"icon_url":null,"img_url":"https://example.com"}]`)
	raw := lobbyPayload(doc, nil)
	var keys []string
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.Token()
	for dec.More() {
		k, _ := dec.Token()
		keys = append(keys, k.(string))
		var skip json.RawMessage
		dec.Decode(&skip)
	}
	want := "name created_at max_players players users scenario launched_scenario_id party_id session_tags campaign_id " +
		"characters imported_characters banned_user_ids is_open invited_users online_user_ids jitsi_room_url jitsi_password " +
		"telegram_topic_id telegram_chat_id telegram_thread_id id master"
	if strings.Join(keys, " ") != want {
		t.Fatalf("порядок полей:\n%s\n%s", strings.Join(keys, " "), want)
	}
	var out struct {
		Players []map[string]any `json:"players"`
	}
	json.Unmarshal(raw, &out)
	p := out.Players[0]
	if p["color"] != "#ffffff" || p["is_ready"] != false || p["img_url"] != "https://example.com/" {
		t.Fatalf("игрок: %v", p)
	}
}

func TestBrokenLobbyGoesOutRaw(t *testing.T) {
	doc := lobbyFixture(`,"max_players":"много"`)
	raw := lobbyPayload(doc, nil)
	want, _ := json.Marshal(doc)
	if string(raw) != string(want) {
		t.Fatalf("got %s", raw)
	}
}

func TestLobbyActionsParseLikePydantic(t *testing.T) {
	parse := func(text string) (lobbyAction, error) {
		var msg map[string]json.RawMessage
		if err := json.Unmarshal([]byte(text), &msg); err != nil {
			t.Fatal(err)
		}
		return parseLobbyAction(msg)
	}
	id := uuid.NewString()
	for _, bad := range []string{
		`{"user_role":"master","msg_type":"user_leave"}`,
		`{"user_role":"player","msg_type":"select_character"}`,
		`{"user_role":"master","msg_type":"select_tags","tags":null}`,
		`{"user_role":"master","msg_type":"set_lobby_open","is_open":"может быть"}`,
		`{"user_role":"user","msg_type":"user_become_player","player":{"character_id":"` + id + `"}}`,
		`{"user_role":"master","msg_type":"close_lobby","created_at":"вчера"}`,
	} {
		if _, err := parse(bad); err == nil {
			t.Errorf("%s: разобралось", bad)
		}
	}
	a, err := parse(`{"user_role":"master","msg_type":"master_deselect_character","player_id":"` + id + `","user_id":"` + id + `"}`)
	if err != nil || a.id.String() != id || a.user == nil {
		t.Fatalf("%v %+v", err, a)
	}
	a, err = parse(`{"user_role":"player","msg_type":"player_ready","is_ready":"yes"}`)
	if err != nil || !a.flag {
		t.Fatalf("%v %+v", err, a)
	}
}

func TestRoomKeyLikePython(t *testing.T) {
	id := uuid.New()
	if roomKey(strings.ToUpper(id.String())) != id.String() || roomKey(" Abc ") != "abc" {
		t.Fatal("ключ комнаты")
	}
}
