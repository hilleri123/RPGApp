package core

import "testing"

// Тот же объект в Python: fingerprint(...) из app/services/card_version.py даёт ba01d42401e061e0.
// Кавычки, перевод строки, HTML, U+2028 и управляющие символы Go должен записать так же, как json.dumps.
func TestFingerprintMatchesPython(t *testing.T) {
	body := map[string]any{
		"name": "Заметка \"кавычки\"\nи перевод <b>&</b>", "tags": []string{"я", "a"}, "sort_order": 3,
		"is_checked": false, "icon_url": nil,
		"nested": map[string]any{"b": 1.5, "a": []any{1, 2, "\u2028\t\x01"}},
		"id":     "6f1c0c1e-0000-4000-8000-000000000001",
	}
	got, err := fingerprint(body)
	if err != nil {
		t.Fatal(err)
	}
	if got != "ba01d42401e061e0" {
		t.Fatalf("отпечаток %s, у Python ba01d42401e061e0", got)
	}
}
