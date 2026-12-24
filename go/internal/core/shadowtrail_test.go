package core

import (
	"encoding/json"
	"testing"
)

func TestShadowTrailTellsRaceFromBug(t *testing.T) {
	var tr shadowTrail
	first := tr.push([]byte(`{"msg_type":"session_update","fields":["dispatches"],"dispatches":[1]}`))
	tr.push([]byte(`{"msg_type":"session_update","fields":["settings"],"settings":{"a":1}}`))
	tr.push([]byte(`{"msg_type":"session_update","fields":["dispatches"],"dispatches":[1,2]}`))

	parse := func(s string) map[string]any {
		var m map[string]any
		if err := json.Unmarshal([]byte(s), &m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	python := parse(`{"msg_type":"session_update","fields":["dispatches"],"dispatches":[1]}`)

	// Go прочёл стол после второй рассылки: так прислал Python следующим пакетом.
	late := parse(`{"msg_type":"session_update","fields":["dispatches"],"dispatches":[1,2]}`)
	if keys := differentKeys(late, python); len(keys) != 1 || keys[0] != "dispatches" {
		t.Fatalf("ключи %v", keys)
	}
	if !tr.laterMatch(first, late, differentKeys(late, python)) {
		t.Fatal("гонку надо узнать по следующему пакету")
	}
	// Такого Python не присылал ни тогда, ни потом — это ошибка Go.
	wrong := parse(`{"msg_type":"session_update","fields":["dispatches"],"dispatches":[3]}`)
	if tr.laterMatch(first, wrong, differentKeys(wrong, python)) {
		t.Fatal("ошибку Go нельзя списать на гонку")
	}
	// Более ранний пакет не в счёт: Go не мог прочесть стол раньше Python.
	if tr.laterMatch(first+2, late, differentKeys(late, python)) {
		t.Fatal("засчитан пакет не позже сверяемого")
	}
	// Поле, которого нет у Go, гонкой не объяснить.
	if tr.laterMatch(first, parse(`{"msg_type":"session_update","fields":["dispatches"]}`), []string{"dispatches"}) {
		t.Fatal("нет поля у Go")
	}
}

func TestShadowTrailObserverDefaultsAreNotReads(t *testing.T) {
	var tr shadowTrail
	first := tr.push([]byte(`{"msg_type":"observer_update","fields":["settings","scenes"],"audio_queue":[{"id":"a"}]}`))
	tr.push([]byte(`{"msg_type":"observer_init","audio_queue":[],"scenes":[2]}`))
	tr.push([]byte(`{"msg_type":"observer_update","fields":["presented_entity"],"audio_queue":[],"scenes":[]}`))
	ours := map[string]any{"msg_type": "observer_update", "audio_queue": []any{}}
	// Пустая очередь оболочки и пакета без вида — это не стол, прочитанный позже.
	if tr.laterMatch(first, ours, []string{"audio_queue"}) {
		t.Fatal("пустое по умолчанию засчитано как гонка")
	}
	if !tr.laterMatch(first, map[string]any{"scenes": []any{2.0}}, []string{"scenes"}) {
		t.Fatal("сцены оболочки — прочитанный стол")
	}
	tr.push([]byte(`{"msg_type":"observer_update","fields":["observers"],"audio_queue":[]}`))
	if !tr.laterMatch(first, ours, []string{"audio_queue"}) {
		t.Fatal("пакет с видом несёт очередь")
	}
}

func TestSeenComparedWithoutOrder(t *testing.T) {
	var a, b any
	_ = json.Unmarshal([]byte(`{"player_seen":[{"entity_type":"npc","entity_id":"b","data_access":"full"},{"entity_type":"npc","entity_id":"a","data_access":"none"}]}`), &a)
	_ = json.Unmarshal([]byte(`{"player_seen":[{"entity_type":"npc","entity_id":"a","data_access":"none"},{"entity_type":"npc","entity_id":"b","data_access":"full"}]}`), &b)
	unorderedSeen(a)
	unorderedSeen(b)
	if where := firstDiff(a, b, ""); where != "" {
		t.Fatal(where)
	}
	_ = json.Unmarshal([]byte(`{"player_seen":[{"entity_type":"npc","entity_id":"a","data_access":"full"},{"entity_type":"npc","entity_id":"b","data_access":"full"}]}`), &b)
	unorderedSeen(b)
	if firstDiff(a, b, "") == "" {
		t.Fatal("другой доступ не замечен")
	}
}
