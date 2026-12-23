package core

import (
	"strings"
	"testing"
)

// Образцы — random.Random(seed).randint(1, d) у Python 3.11.
func TestPyRandomMatchesPython(t *testing.T) {
	dice := []int{6, 6, 8, 20, 4, 100, 12, 1, 6, 10}
	cases := map[string][]int{
		"seed-1":                          {4, 4, 8, 5, 2, 38, 1, 1, 1, 7},
		"":                                {4, 5, 4, 13, 2, 44, 10, 1, 5, 6},
		"Ёжик:2":                          {4, 5, 1, 10, 4, 58, 12, 1, 5, 8},
		strings.Repeat("x", 300):          {2, 1, 1, 2, 2, 96, 11, 1, 5, 1},
		"data:image/png;base64,AAAA:salt": {1, 4, 7, 15, 1, 40, 2, 1, 4, 4},
	}
	for seed, want := range cases {
		r := newPyRandom(seed)
		for i, d := range dice {
			if got := r.randint(1, d); got != want[i] {
				t.Fatalf("seed %.20q, бросок %d (d%d): %d, у Python %d", seed, i, d, got, want[i])
			}
		}
	}
}
