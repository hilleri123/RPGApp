package core

import (
	"bufio"
	"encoding/json"
	"os"
	"testing"
)

// Тела всех сообщений сокета так, как их шлёт test_access.py, и ответ pydantic: разобрал ли он
// сообщение (SessionActionBase.parse_action). Разбор Go должен сказать то же: от этого зависит,
// отказ это (failed=false) или сбой (failed=true).
func TestSocketBodiesParseLikePydantic(t *testing.T) {
	f, err := os.Open("testdata/ws_bodies.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	n := 0
	for sc.Scan() {
		var row struct {
			Kind, Role string
			PyOK       bool `json:"py_ok"`
			Body       json.RawMessage
		}
		if err := json.Unmarshal(sc.Bytes(), &row); err != nil {
			t.Fatal(err)
		}
		n++
		b, err := parseBody(row.Body)
		goOK := false
		if err == nil {
			_, goOK = parseAction(b)
		}
		if goOK != row.PyOK {
			t.Errorf("%s %s: pydantic разбирает — %v, Go — %v", row.Role, row.Kind, row.PyOK, goOK)
		}
	}
	if n < 100 {
		t.Fatalf("образцов %d, ждали все сообщения", n)
	}
}

func TestLaxIntLikePydantic(t *testing.T) {
	for raw, want := range map[string]bool{`5`: true, `true`: true, `1.0`: true, `"12"`: true, `1.5`: false,
		`"x"`: false, `null`: false, `[]`: false} {
		if got := laxIntJSON(json.RawMessage(raw)); got != want {
			t.Errorf("%s: %v, ждали %v", raw, got, want)
		}
	}
}
