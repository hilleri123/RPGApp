package core

import (
	"encoding/hex"
	"reflect"
	"testing"
)

// Образцы — roll_from_seed и base64.b64decode(validate=False) у Python.
func TestRollFromSeedMatchesPython(t *testing.T) {
	cases := []struct {
		seed, expr  string
		dice, sides []int
	}{
		{"seed-1", "2d6", []int{4, 4}, []int{6, 6}},
		{"seed-1:a1", "1d6+1d8", []int{4, 5}, []int{6, 8}},
		{"x", "", []int{6, 3}, []int{6, 6}},
		{"x", "к4+1", []int{6, 3}, []int{6, 6}},
		{"Ёж", "3D10 + 2d4", []int{1, 8, 5, 3, 3}, []int{10, 10, 10, 4, 4}},
		{"data:image/png;base64,AAAA:salt", "d20", []int{1, 4}, []int{6, 6}},
		{"q", "0d6", []int{}, []int{}},
		{"q", "1d1", []int{1}, []int{1}},
	}
	for _, c := range cases {
		dice, sides, err := rollFromSeed(c.seed, c.expr)
		if err != nil || !reflect.DeepEqual(dice, c.dice) || !reflect.DeepEqual(sides, c.sides) {
			t.Errorf("%q %q: %v %v %v, у Python %v %v", c.seed, c.expr, dice, sides, err, c.dice, c.sides)
		}
	}
	if _, _, err := rollFromSeed("q", "1d0"); err == nil {
		t.Error("куб без граней: у Python ValueError")
	}
	done, err := rollAsked(&Media{Root: t.TempDir()}, "seed-1", rollAsk{Expression: "1d6+1d8", Salt: "a1"})
	if err != nil || done["seed_hash"] != "4318e862245709cf" || done["total"] != 9 || done["seed_image"] != (*string)(nil) {
		t.Errorf("бросок с солью: %v %v", done, err)
	}
}

func TestPyB64decode(t *testing.T) {
	want := map[string]string{"AAAA": "000000", "AAA=": "0000", "AA==AAAA": "00", "QUJD\nREVG": "414243444546",
		"QUJ": "-", "!!QUJD": "414243", "QQ==QQ==": "41", "QUJDRA=": "-", "QUJDRA==extra": "41424344"}
	for in, exp := range want {
		out, ok := pyB64decode(in)
		got := "-"
		if ok {
			got = hex.EncodeToString(out)
		}
		if got != exp {
			t.Errorf("%q: %s, у Python %s", in, got, exp)
		}
	}
}
