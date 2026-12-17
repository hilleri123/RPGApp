package rules_test

import (
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"math/bits"
	"regexp"
	"slices"
	"strconv"
	"testing"

	"rpg/internal/rules"
)

// Кости бросает ядро на Python: random.Random(рисунок).randint(1, грани). Тестам нужны те же числа.

type mersenne struct {
	mt [624]uint32
	i  int
}

func seeded(seed string) *mersenne {
	hash := sha512.Sum512([]byte(seed))
	raw := append([]byte(seed), hash[:]...)
	var key []uint32
	for end := len(raw); end > 0; end -= 4 {
		var word uint32
		for _, b := range raw[max(0, end-4):end] {
			word = word<<8 | uint32(b)
		}
		key = append(key, word)
	}
	for len(key) > 1 && key[len(key)-1] == 0 {
		key = key[:len(key)-1]
	}

	m := &mersenne{i: 624}
	m.mt[0] = 19650218
	for i := 1; i < 624; i++ {
		m.mt[i] = 1812433253*(m.mt[i-1]^m.mt[i-1]>>30) + uint32(i)
	}
	i, j := 1, 0
	next := func() {
		if i++; i >= 624 {
			m.mt[0], i = m.mt[623], 1
		}
	}
	for range max(624, len(key)) {
		m.mt[i] = (m.mt[i] ^ (m.mt[i-1]^m.mt[i-1]>>30)*1664525) + key[j] + uint32(j)
		next()
		j = (j + 1) % len(key)
	}
	for range 623 {
		m.mt[i] = (m.mt[i] ^ (m.mt[i-1]^m.mt[i-1]>>30)*1566083941) - uint32(i)
		next()
	}
	m.mt[0] = 1 << 31
	return m
}

func (m *mersenne) next() uint32 {
	if m.i == 624 {
		for k := range 624 {
			y := m.mt[k]&(1<<31) | m.mt[(k+1)%624]&(1<<31-1)
			m.mt[k] = m.mt[(k+397)%624] ^ y>>1
			if y&1 == 1 {
				m.mt[k] ^= 0x9908b0df
			}
		}
		m.i = 0
	}
	y := m.mt[m.i]
	m.i++
	y ^= y >> 11
	y ^= y << 7 & 0x9d2c5680
	y ^= y << 15 & 0xefc60000
	return y ^ y>>18
}

func (m *mersenne) die(sides int) int {
	for {
		if r := int(m.next() >> (32 - bits.Len(uint(sides)))); r < sides {
			return r + 1
		}
	}
}

var terms = regexp.MustCompile(`(\d+)\s*d\s*(\d+)`)

// throw — то, что отвечает на просьбу правил ядро.
func throw(ask rules.Ask) rules.Roll {
	text := ask.Seed
	if ask.Salt != "" {
		text += ":" + ask.Salt
	}
	hash := func(s string, n int) string {
		sum := sha256.Sum256([]byte(s))
		return hex.EncodeToString(sum[:])[:n]
	}
	roll := rules.Roll{Expression: ask.Expression, SeedHash: hash(text, 16), Gesture: hash(ask.Seed, 32)}
	m := seeded(text)
	for _, term := range terms.FindAllStringSubmatch(ask.Expression, -1) {
		count, _ := strconv.Atoi(term[1])
		sides, _ := strconv.Atoi(term[2])
		for range count {
			value := m.die(sides)
			roll.Dice, roll.Sides, roll.Total = append(roll.Dice, value), append(roll.Sides, sides), roll.Total+value
		}
	}
	return roll
}

func TestDiceLikePython(t *testing.T) {
	// random.Random("жест"), затем randint(1, 6), (1, 20), (1, 100), (1, 8).
	m := seeded("жест")
	got := []int{m.die(6), m.die(20), m.die(100), m.die(8)}
	if want := []int{6, 19, 74, 6}; !slices.Equal(got, want) {
		t.Fatalf("%v, а Python даёт %v", got, want)
	}
}
