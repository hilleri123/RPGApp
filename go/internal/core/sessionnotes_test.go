package core

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func TestEnsureKindTags(t *testing.T) {
	cases := []struct {
		tags, note []string
		role       string
		want       []string
	}{
		{nil, nil, "master", []string{kindPlot}},
		{nil, nil, "player", []string{kindDispatch}},
		{[]string{"task"}, nil, "player", []string{"task", kindTask}},
		{[]string{"a", " "}, []string{"a", kindDispatch}, "master", []string{"a", kindDispatch}},
		{[]string{kindTask}, []string{"x"}, "master", []string{kindTask, "x"}},
	}
	for _, c := range cases {
		if got := ensureKindTags(c.tags, c.note, c.role); !slices.Equal(got, c.want) {
			t.Errorf("ensureKindTags(%v, %v, %s) = %v, want %v", c.tags, c.note, c.role, got, c.want)
		}
	}
}

const sampleDispatch = `{"id":"4b1c7f9e-1f0e-4d7a-9c1e-2a3b4c5d6e7f","sent_at":"2026-12-23T10:00:00.5Z",` +
	`"sender_id":"0a1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d","sender_role":"master","sender_name":"М",` +
	`"note":{"name":"Слух","text":null,"allowed_character_shown_json":null,"icon_url":null,"img_url":null,"tags":[],` +
	`"is_checked":false,"owner_user_id":null,"owner_role":null,"parent_note_id":null,"sort_order":0,"card_version":null,` +
	`"id":"5c2d8a0f-2a1f-4e8b-8d2f-3b4c5d6e7f80","character_shown":null,"source_entity_id":null},` +
	`"recipient_user_ids":[],"recipient_character_ids":[],"tags":["kind:plot"],"read_by":[],"read_at_by":{},` +
	`"revoked_at":null,"edited_at":null,"edited_by":null}`

func TestReadDispatchTakesOnlyModelBodies(t *testing.T) {
	if _, ok := readDispatch(json.RawMessage(sampleDispatch)); !ok {
		t.Fatal("тело модели не разобрано")
	}
	bad := map[string]string{
		"верхний регистр uuid": strings.Replace(sampleDispatch, "4b1c7f9e", "4B1C7F9E", 1),
		"нет ключа":            strings.Replace(sampleDispatch, `,"edited_by":null`, "", 1),
		"чужая роль":           strings.Replace(sampleDispatch, `"sender_role":"master"`, `"sender_role":"gm"`, 1),
		"заметка без ключа":    strings.Replace(sampleDispatch, `"source_entity_id":null`, `"x":null`, 1),
	}
	for what, body := range bad {
		if _, ok := readDispatch(json.RawMessage(body)); ok {
			t.Errorf("%s: разобрано, а должно уйти Python", what)
		}
	}
}

func TestReadAtByKeepsOrder(t *testing.T) {
	d, _ := readDispatch(json.RawMessage(sampleDispatch))
	at := string(d.raw.get("read_at_by"))
	got, err := parseOrdered(&at).with("b", jsonRaw(1)).with("a", jsonRaw(2)).MarshalJSON()
	if err != nil || string(got) != `{"b":1,"a":2}` {
		t.Fatalf("read_at_by = %s, %v", got, err)
	}
}
