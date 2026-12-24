package core

import (
	"errors"
	"testing"
)

// data.add как old + by у Python: целые — целое любой длины, с дробью — float в записи repr.
func TestDataAddLikePython(t *testing.T) {
	for _, c := range []struct{ data, by, want string }{
		{`{"x": 1.5}`, `1`, `{"x":2.5}`},
		{`{"x": 2}`, `0.5`, `{"x":2.5}`},
		{`{"x": 0.1}`, `0.2`, `{"x":0.30000000000000004}`},
		{`{"x": 1e15}`, `1e15`, `{"x":2000000000000000.0}`},
		{`{"x": 9999999999999999}`, `1`, `{"x":10000000000000000}`},
		{`{"x": 0.0}`, `3`, `{"x":3}`}, // 0.0 ложно: holder.get(...) or 0 — целый ноль
		{`{}`, `-1.25`, `{"x":-1.25}`},
		{`{"x": 5}`, `2.0`, `{"x":7.0}`},
	} {
		ops, ok := planText(t, `[{"op": "data.add", "kind": "character", "id": "`+someID+`", "path": ["x"], "by": `+c.by+`}]`)
		if !ok || len(ops) != 1 || ops[0].bad != nil {
			t.Fatalf("%s: %v %+v", c.by, ok, ops)
		}
		data, err := parseTree([]byte(c.data))
		if err != nil {
			t.Fatal(err)
		}
		if err := ops[0].change(data, emptyObject()); err != nil {
			t.Fatalf("%s + %s: %v", c.data, c.by, err)
		}
		got, _ := data.MarshalJSON()
		if string(got) != c.want {
			t.Errorf("%s + %s: Go %s, Python %s", c.data, c.by, got, c.want)
		}
	}
	// Сумма за пределами float: json.dumps записал бы Infinity — такое ведёт Python.
	ops, _ := planText(t, `[{"op": "data.add", "kind": "character", "id": "`+someID+`", "path": ["x"], "by": 1e308}]`)
	data, _ := parseTree([]byte(`{"x": 1.7e308}`))
	if err := ops[0].change(data, emptyObject()); !errors.Is(err, errHandOff) {
		t.Fatalf("ждали errHandOff: %v", err)
	}
	// Строка с числом — не число: Python упадёт TypeError.
	if _, ok := planText(t, `[{"op": "data.add", "kind": "character", "id": "`+someID+`", "path": ["x"], "by": "1"}]`); ok {
		t.Fatal("строку Go прибавлять не должен")
	}
}
