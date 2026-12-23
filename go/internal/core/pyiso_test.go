package core

import "testing"

// Ответы datetime.fromisoformat из Python 3.11 ядра.
func TestPyFromISO(t *testing.T) {
	for v, want := range map[string]bool{
		"1200-05-01T21:30:00":          true,
		"1200-05-01":                   true,
		"1200-05-01 21:30":             true,
		"2026-01-01T10":                true,
		"2026-01-01T1030":              true,
		"2026-01-01T103000":            true,
		"2026-01-01T10:30:00.5":        true,
		"2026-01-01T10:30:00.123456":   true,
		"2026-01-01T10:30:00.1234567":  true,
		"2026-01-01T10:30:00,5":        true,
		"2026-01-01T10:30:00Z":         true,
		"2026-01-01T10:30:00+03:00":    true,
		"2026-01-01T10:30:00+0300":     true,
		"2026-01-01T10:30:00+03":       true,
		"2026-01-01T10:30:00-05:30:15": true,
		"20260101":                     true,
		"20260101T1030":                true,
		"2026-13-01":                   false,
		"2026-02-30":                   false,
		"2026-02-29":                   false,
		"2024-02-29":                   true,
		"2026-01-01T25:00":             false,
		"2026-01-01T10:60":             false,
		"bad":                          false,
		"":                             false,
		"2026-01":                      false,
		"2026-01-01T":                  false,
		"2026-01-01Я10:00":             true,
		"2026-W01-1":                   true,
		"2026W011":                     true,
		"2026-01-01T10:30:00.":         false,
		"2026-01-01T10:3":              false,
		"0000-01-01":                   false,
		"2026-01-01T10:30:60":          false,
		"2026-01-01T10:30:00+24:00":    false,
		"2026-01-01x":                  false,
	} {
		if got := pyFromISO(v); got != want {
			t.Errorf("%q: %v, у Python %v", v, got, want)
		}
	}
}
