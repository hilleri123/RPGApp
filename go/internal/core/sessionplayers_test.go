package core

import (
	"strings"
	"testing"
)

// Список игроков Go переписывает видом модели, но тела контейнеров персонажа — как были:
// ключи в том порядке, в каком их записал model_dump, а не по алфавиту.
func TestCanonicalPlayersKeepContainerKeyOrder(t *testing.T) {
	container := `{"id":"c1","scenario_id":"s1","data":{},"owner_type":"character","owner_id":"h1",` +
		`"open_to_players":false,"name":"Рюкзак","sort_order":0,"items":[{"tags":[],"description_for_master":"тайна",` +
		`"id":"i1","qty":1}]}`
	doc := `[{"game_session_id":"9b1d5f4e-1f53-4c55-8f54-0b6f0f6a3b11","character_id":"5f0c8f1e-3b8a-4c9e-9a51-2b6c2c9d1a11",` +
		`"name":"Игрок","id":"0e1c7b0e-7d1a-4f5e-9a51-2b6c2c9d1a11","application_id":null,` +
		`"joined_at":"2026-01-01T00:00:00Z","user":{"email":"a@b.c","full_name":"Игрок",` +
		`"id":"1e1c7b0e-7d1a-4f5e-9a51-2b6c2c9d1a11","is_admin":false,"can_be_master":false,"is_active":true,` +
		`"telegram_id":null,"icon_url":null,"img_url":null},"is_ready":true,"is_active":true,"color":"#123456",` +
		`"icon_url":null,"img_url":null,"character":{"name":"Бран","short_desc":null,"story":null,"icon_url":null,` +
		`"img_url":null,"tags":[],"location_id":null,"bound_user_id":null,"card_version":null,` +
		`"id":"5f0c8f1e-3b8a-4c9e-9a51-2b6c2c9d1a11","application_id":null,"source_entity_id":null,"copied_from":null,` +
		`"data":{"z":1,"a":2},"owned_items":[],"containers":[` + container + `]},` +
		`"character_snapshot":{"x":1},"character_source_type":"scenario"}]`
	out, ok := canonicalPlayers(doc)
	if !ok {
		t.Fatal("список игроков не пересобран")
	}
	if !strings.Contains(string(out), container) {
		t.Fatalf("контейнер переписан иначе:\n%s", out)
	}
	if !strings.Contains(string(out), `"data":{"z":1,"a":2}`) {
		t.Fatalf("data персонажа переписана иначе:\n%s", out)
	}
	if strings.Contains(string(out), "character_snapshot") || strings.Contains(string(out), "character_source_type") {
		t.Fatalf("лишние ключи остались:\n%s", out)
	}
}
