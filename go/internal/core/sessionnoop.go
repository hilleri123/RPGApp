package core

import (
	"context"
	"encoding/json"
	"math"
	"regexp"
	"strings"

	"github.com/google/uuid"
)

// Сообщения, у которых в схеме Python есть класс, а у сокета нет ветки (routes/websocket/session.py):
// pydantic их разбирает, perform отвечает ok=False. Так и Go: отказ без записи, failed=false.
// Не прошло проверку модели — failed=true, это решает sessionAlone.

type noopField struct {
	name     string
	kind     string // uuid, any, int, counter
	required bool
}

var noopActions = map[[2]string][]noopField{
	{"master", "move_character_to_location"}:     {{"character_id", "uuid", true}, {"location_id", "uuid", true}},
	{"master", "merge_scene"}:                    {{"scene_id", "uuid", true}, {"to_scene_id", "uuid", true}},
	{"master", "set_main_scene"}:                 {{"scene_id", "uuid", true}},
	{"master", "update_stat"}:                    {{"character_id", "uuid", true}},
	{"master", "add_stat"}:                       {{"character_id", "uuid", true}},
	{"master", "create_location"}:                {{"location", "any", true}},
	{"master", "update_location"}:                {{"location", "any", true}},
	{"master", "create_item"}:                    {{"scene_id", "uuid", true}, {"item", "any", true}},
	{"master", "create_npc"}:                     {{"scene_id", "uuid", true}, {"npc", "any", true}},
	{"master", "update_item"}:                    {{"scene_id", "uuid", true}, {"item", "any", true}},
	{"master", "update_npc"}:                     {{"scene_id", "uuid", true}, {"npc", "any", true}},
	{"master", "delete_item"}:                    {{"item_id", "uuid", true}},
	{"master", "delete_npc"}:                     {{"npc_id", "uuid", true}},
	{"master", "update_character"}:               {{"character", "any", true}},
	{"master", "note_delete"}:                    {{"note_id", "uuid", true}},
	{"master", "counter_create"}:                 {{"counter", "counter", true}},
	{"master", "counter_delete"}:                 {{"counter_id", "uuid", true}},
	{"master", "counter_value_change"}:           {{"counter_id", "uuid", true}, {"value", "int", true}},
	{"player", "update_stat"}:                    {{"character_id", "uuid", true}},
	{"player", "add_stat"}:                       {{"character_id", "uuid", true}},
	{"player", "player_list_replace_characters"}: {},
	{"player", "move_item"}: {{"item_id", "uuid", true}, {"to_character_id", "uuid", false},
		{"to_npc_id", "uuid", false}, {"to_location_id", "uuid", false}},
	{"player", "use_item"}: {{"item_id", "uuid", true}, {"body_id", "uuid", true}, {"use_id", "uuid", false}},
}

func parseNoopAction(b *Body) (wsAction, bool) {
	role, kind, ok := actionBase(b)
	if !ok {
		return wsAction{}, false
	}
	fields, known := noopActions[[2]string{role, kind}]
	if !known {
		return wsAction{}, false
	}
	for _, f := range fields {
		raw := b.Raw(f.name)
		if raw == nil {
			if f.required {
				return wsAction{}, false
			}
			continue
		}
		switch f.kind {
		case "uuid":
			if isNull(raw) {
				if f.required {
					return wsAction{}, false
				}
				continue
			}
			if b.UUID(f.name) == nil {
				return wsAction{}, false
			}
		case "int":
			if !laxIntJSON(raw) {
				return wsAction{}, false
			}
		case "counter":
			if !plainCounter(raw) {
				return wsAction{}, false
			}
		}
	}
	if b.Err() != nil {
		return wsAction{}, false
	}
	return wsAction{role: role, kind: kind, fields: []string{},
		run: func(context.Context, *Server, *liveWorld, User) (bool, error) { return false, nil }}, true
}

// plainCounter — CounterCreate в простом виде: имя строкой, числа целыми, теги строками.
// Что pydantic привёл бы к другому типу, Go не разбирает.
func plainCounter(raw json.RawMessage) bool {
	var c map[string]json.RawMessage
	if json.Unmarshal(raw, &c) != nil || c == nil {
		return false
	}
	var name string
	if json.Unmarshal(c["name"], &name) != nil {
		return false
	}
	for k, v := range c {
		switch k {
		case "name":
		case "description":
			var s *string
			if json.Unmarshal(v, &s) != nil {
				return false
			}
		case "value", "min_value", "max_value":
			if isNull(v) {
				if k == "value" {
					return false
				}
				continue
			}
			if !laxIntJSON(v) {
				return false
			}
		case "character_id":
			var s *string
			if json.Unmarshal(v, &s) != nil {
				return false
			}
			if s != nil {
				if _, err := uuid.Parse(*s); err != nil {
					return false
				}
			}
		case "tags":
			var tags *[]string
			if json.Unmarshal(v, &tags) != nil {
				return false
			}
		}
	}
	return true
}

// laxIntJSON — int у pydantic в нестрогом режиме: целое, дробь без остатка, true/false и строка
// из цифр. Остальное Go не разбирает.
func laxIntJSON(raw json.RawMessage) bool {
	switch t := strings.TrimSpace(string(raw)); {
	case t == "true" || t == "false":
		return true
	case strings.HasPrefix(t, `"`):
		var v string
		return json.Unmarshal(raw, &v) == nil && digitsOnly.MatchString(v)
	}
	var n json.Number
	if json.Unmarshal(raw, &n) != nil {
		return false
	}
	if _, err := n.Int64(); err == nil {
		return true
	}
	f, err := n.Float64()
	return err == nil && f == math.Trunc(f) && !math.IsInf(f, 0)
}

var digitsOnly = regexp.MustCompile(`^-?[0-9]+$`)
