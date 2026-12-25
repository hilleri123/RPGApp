package core

import (
	"encoding/json"
	"testing"
)

// Ответы str.lower у Python: Σ в конце слова — «ς», иначе «σ».
const pyLowerCases = `{"ΟΔΟΣ": "οδος", "ΟΔΟΣ ΚΑΙ": "οδος και", "Σ": "σ", "ΑΣ.": "ας.", "ΑΣ'Α": "ασ'α", "ΑΣ1": "ας1", "İΣ": "i̇ς", "aΣ̈": "aς̈", "ΣΑ": "σα", "ά Σ": "ά σ", "Ας Σ Α": "ας σ α", "ΜΑΣ!": "μας!", "xΣ­Σ": "xσ­ς", "Привет ΣΑΣ": "привет σας"}`

func TestPyLowerLikePython(t *testing.T) {
	var cases map[string]string
	if err := json.Unmarshal([]byte(pyLowerCases), &cases); err != nil {
		t.Fatal(err)
	}
	for in, want := range cases {
		if got := pyLower(in); got != want {
			t.Errorf("pyLower(%q) = %q, Python: %q", in, got, want)
		}
	}
}
