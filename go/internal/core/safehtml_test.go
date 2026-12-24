package core

import (
	"encoding/json"
	"os"
	"testing"
)

// Образцы записал сам Python: safe_html из app/services/safe_html.py (testdata/safe_html.json).
func TestSafeHTMLLikePython(t *testing.T) {
	raw, err := os.ReadFile("testdata/safe_html.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases [][2]string
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		if got := safeHTML(c[0]); got != c[1] {
			t.Errorf("safeHTML(%q)\n  Go:     %q\n  Python: %q", c[0], got, c[1])
		}
	}
}
