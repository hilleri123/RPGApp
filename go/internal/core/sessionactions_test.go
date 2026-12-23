package core

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestClientMsgID(t *testing.T) {
	for raw, want := range map[string]string{
		`" abc "`: "abc", `""`: "", `"  "`: "", `5`: "", `null`: "",
		`"` + strings.Repeat("я", 128) + `"`: strings.Repeat("я", 128),
		`"` + strings.Repeat("я", 129) + `"`: "",
	} {
		if got := clientMsgID(json.RawMessage(raw)); got != want {
			t.Errorf("%s: %q, want %q", raw, got, want)
		}
	}
	if clientMsgID(nil) != "" {
		t.Error("nil")
	}
}

func TestParseWallet(t *testing.T) {
	const hero = `"6f1c2d3e-0000-4000-8000-000000000001"`
	cases := map[string]bool{
		`{"user_role":"master","msg_type":"wallet_adjust","character_id":` + hero + `,"currency":"coin","amount":5}`:                           true,
		`{"user_role":"master","msg_type":"wallet_adjust","character_id":` + hero + `,"currency":"coin","amount":"5"}`:                         true,
		`{"user_role":"master","msg_type":"wallet_adjust","character_id":` + hero + `,"currency":"coin","amount":1.5}`:                         false,
		`{"user_role":"master","msg_type":"wallet_adjust","character_id":null,"currency":"coin","amount":5}`:                                   false,
		`{"user_role":"master","msg_type":"wallet_adjust","character_id":` + hero + `,"amount":5}`:                                             false,
		`{"user_role":"master","msg_type":"wallet_adjust","character_id":` + hero + `,"currency":"coin"}`:                                      false,
		`{"user_role":"master","msg_type":"wallet_adjust","character_id":` + hero + `,"currency":"coin","amount":5,"reason":null}`:             false,
		`{"user_role":"master","msg_type":"wallet_adjust","character_id":` + hero + `,"currency":"coin","amount":5,"user_id":"x"}`:             false,
		`{"user_role":"master","msg_type":"wallet_adjust","character_id":` + hero + `,"currency":"coin","amount":5,"created_at":"2026-01-01"}`: false,
		`{"user_role":"player","msg_type":"wallet_adjust","character_id":` + hero + `,"currency":"coin","amount":5}`:                           false,
		`{"user_role":"master","msg_type":"wallet_transfer","to_character_id":` + hero + `,"currency":"coin","amount":5}`:                      false,
		`{"user_role":"player","msg_type":"wallet_transfer","to_character_id":` + hero + `,"currency":"coin","amount":5}`:                      true,
		`{"user_role":"master","msg_type":"wallet_convert","from_currency":"a","to_currency":"b","amount":5}`:                                  false,
		`{"user_role":"player","msg_type":"wallet_convert","from_currency":"a","to_currency":"b","amount":5}`:                                  true,
		`{"user_role":"master","msg_type":"move_item"}`:                                                                                        false,
		`[1]`: false,
	}
	for raw, want := range cases {
		b, err := parseBody([]byte(raw))
		got := false
		if err == nil {
			_, got = parseWallet(b)
		}
		if got != want {
			t.Errorf("%s: %v, want %v", raw, got, want)
		}
	}
}
