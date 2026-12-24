package core

import (
	"encoding/json"
	"os"
	"strconv"
	"testing"
)

// Таблицу записал сам Python: float.hex() и json.dumps того же числа.
func TestPyFloatReprLikePython(t *testing.T) {
	raw, err := os.ReadFile("testdata/py_floats.json")
	if err != nil {
		t.Fatal(err)
	}
	var rows [][2]string
	if err := json.Unmarshal(raw, &rows); err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		f, err := strconv.ParseFloat(r[0], 64)
		if err != nil {
			t.Fatalf("%s: %v", r[0], err)
		}
		if got := pyFloatRepr(f); got != r[1] {
			t.Errorf("%s: Go %s, Python %s", r[0], got, r[1])
		}
		if got := pyNumber(json.Number(r[1])); got != r[1] && r[1] != "-0.0" {
			t.Errorf("pyNumber %s: Go %s", r[1], got)
		}
	}
}
