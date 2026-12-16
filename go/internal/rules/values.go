package rules

import (
	"encoding/json"
	"slices"
	"strconv"
	"strings"
)

// Int — целое из значения JSON: число, строка с числом. Всё прочее — ноль.
func Int(value any) int {
	switch v := value.(type) {
	case int:
		return v
	case float64:
		return int(v)
	case json.Number:
		f, _ := v.Float64()
		return int(f)
	case string:
		n, _ := strconv.Atoi(strings.TrimSpace(v))
		return n
	}
	return 0
}

// Text — строка без пробелов по краям. Не строка — пусто.
func Text(value any) string {
	s, _ := value.(string)
	return strings.TrimSpace(s)
}

// IDs — непустые строки списка без повторов.
func IDs(value any) []string {
	list, _ := value.([]any)
	out := make([]string, 0, len(list))
	for _, item := range list {
		if s := Text(item); s != "" && !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}
