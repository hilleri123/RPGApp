package core

import (
	"encoding/json"
	"testing"
)

func planText(t *testing.T, ops string) ([]turnOp, bool) {
	t.Helper()
	var list []json.RawMessage
	if err := json.Unmarshal([]byte(ops), &list); err != nil {
		t.Fatal(err)
	}
	return planOps(list)
}

const someID = "11111111-2222-3333-4444-555555555555"

// Описанное неверно Go отдаёт Python: его текст ошибки (KeyError, TypeError) Go не повторит.
func TestItemOpsHandOffWhatPythonReadsWithException(t *testing.T) {
	for _, ops := range []string{
		`[{"op": "item.move", "id": "` + someID + `"}]`,
		`[{"op": "item.move", "id": "` + someID + `", "to": "сумка"}]`,
		`[{"op": "item.move", "id": "` + someID + `", "to": {"kind": "npc", "id": "` + someID + `"}, "qty": "1_0"}]`,
		`[{"op": "item.move", "id": "` + someID + `", "to": {"kind": "npc", "id": "` + someID + `"}, "qty": "2.0"}]`,
		`[{"op": "item.remove", "id": "` + someID + `", "qty": "+-2"}]`,
		`[{"op": "item.move", "id": "` + someID + `", "to": {"kind": "npc", "id": "` + someID + `"}, "qty": 1.5}]`,
		`[{"op": "item.remove", "id": "` + someID + `", "qty": true}]`,
		`[{"op": "item.add", "to": {"kind": "npc", "id": "` + someID + `"}, "item": {"name": "a", "data": [1]}}]`,
		`[{"op": "item.add", "to": {"kind": "npc", "id": "` + someID + `"}, "item": {"name": "a", "tags": ["x", "x"]}}]`,
		`[{"op": "money.add", "id": "` + someID + `", "currency": "coin"}]`,
		`[{"op": "money.add", "id": "` + someID + `", "currency": "coin", "amount": true}]`,
		`[{"op": "money.add", "id": "` + someID + `", "currency": 1, "amount": 1}]`,
		`[{"op": "money.add", "id": "` + someID + `", "currency": "coin", "amount": 1, "reason": 5}]`,
	} {
		if _, ok := planText(t, ops); ok {
			t.Errorf("Go взялся за %s", ops)
		}
	}
}

// Предмет без имени: Python сначала ищет адресата и только потом падает на given["name"] —
// Go отказывает тем же KeyError уже после адресата, а неверный адресат отказывает раньше.
func TestItemAddWithoutNameRefusesAfterTarget(t *testing.T) {
	ops, ok := planText(t, `[{"op": "item.add", "to": {"kind": "npc", "id": "`+someID+`"}, "item": {"description": 5}}]`)
	if !ok || len(ops) != 1 || ops[0].bad != nil || ops[0].item == nil || !ops[0].item.noName {
		t.Fatalf("%v %+v", ok, ops)
	}
	if err := keyMissing("item.add", "name"); err.Error() != "Операция item.add описана неверно: KeyError('name')" {
		t.Fatal(err)
	}
	ops, ok = planText(t, `[{"op": "item.add", "to": {"kind": "location", "id": "`+someID+`"}, "item": {}}, {"x": 1}]`)
	if !ok || len(ops) != 1 || !ops[0].to.refuses() {
		t.Fatalf("%v %+v", ok, ops)
	}
}

// Неверный id предмета — отказ сразу, неверный адресат — после проверки самого предмета.
// Дальше такой операции Python не идёт: следующие Go не разбирает.
func TestItemOpsRefusalsKeepPythonOrder(t *testing.T) {
	ops, ok := planText(t, `[{"op": "item.move", "id": "не-id"}, {"op": "?"}]`)
	if !ok || len(ops) != 1 || ops[0].bad == nil || ops[0].bad.Error() != "Неверный id не-id" {
		t.Fatalf("%v %+v", ok, ops)
	}
	ops, ok = planText(t, `[{"op": "item.move", "id": "`+someID+`", "to": {"kind": "npc", "id": null}}, {"x": 1}]`)
	if !ok || len(ops) != 1 || ops[0].bad != nil || ops[0].to.bad == nil || ops[0].to.bad.Error() != "Неверный id None" {
		t.Fatalf("%v %+v", ok, ops)
	}
	ops, ok = planText(t, `[{"op": "item.add", "to": {"kind": "location", "id": "`+someID+`"}, "item": {"name": "a"}}, {"x": 1}]`)
	if !ok || len(ops) != 1 {
		t.Fatalf("%v %+v", ok, ops)
	}
	ops, ok = planText(t, `[{"op": "money.add", "id": "`+someID+`", "currency": "coin", "amount": null},
		{"op": "item.remove", "id": "`+someID+`", "qty": 2}]`)
	if !ok || len(ops) != 2 || ops[0].amount != 0 || ops[1].qty == nil || *ops[1].qty != 2 {
		t.Fatalf("%v %+v", ok, ops)
	}
}

func TestItemAddReadsLikePython(t *testing.T) {
	ops, ok := planText(t, `[{"op": "item.add", "to": {"kind": "character", "id": "`+someID+`"},
		"item": {"name": "Зелье", "description": "лечит", "data": {}, "tags": [], "qty": 2}}]`)
	if !ok || len(ops) != 1 {
		t.Fatalf("%v %+v", ok, ops)
	}
	it := ops[0].item
	if it.name != "Зелье" || it.description == nil || *it.description != "лечит" || it.qty == nil || *it.qty != 2 {
		t.Fatalf("%+v", it)
	}
	if raw, _ := it.data.MarshalJSON(); string(raw) != "{}" || len(it.tags) != 0 || it.tags == nil {
		t.Fatalf("%s %v", raw, it.tags)
	}
}

// Количество строкой Python читает через int(): Go берёт целое, а в отказе пишет строку как есть.
func TestItemQtyAsTextLikePython(t *testing.T) {
	ops, ok := planText(t, `[{"op": "item.move", "id": "`+someID+`", "to": {"kind": "npc", "id": "`+someID+`"}, "qty": "2"},
		{"op": "item.remove", "id": "`+someID+`", "qty": " -3 "},
		{"op": "item.add", "to": {"kind": "npc", "id": "`+someID+`"}, "item": {"name": "a", "qty": "+4"}}]`)
	if !ok || len(ops) != 3 || *ops[0].qty != 2 || *ops[1].qty != -3 || ops[1].qtyText != " -3 " || *ops[2].item.qty != 4 {
		t.Fatalf("%v %+v", ok, ops)
	}
}
