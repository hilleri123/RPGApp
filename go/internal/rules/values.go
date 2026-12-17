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

// ParseInt — то же, что Int, но отличает ноль от «это не число».
func ParseInt(value any) (int, bool) {
	switch v := value.(type) {
	case int, float64:
		return Int(v), true
	case json.Number:
		_, err := v.Float64()
		return Int(v), err == nil
	case string:
		n, err := strconv.Atoi(strings.TrimSpace(v))
		return n, err == nil
	}
	return 0, false
}

// Map — объект JSON. Не объект — nil.
func Map(value any) map[string]any {
	m, _ := value.(map[string]any)
	return m
}

// List — список JSON. Не список — nil.
func List(value any) []any {
	l, _ := value.([]any)
	return l
}

// Bool — истина в том же смысле, что у экрана: true, ненулевое число, непустая строка.
func Bool(value any) bool {
	switch v := value.(type) {
	case bool:
		return v
	case string:
		return v != ""
	case []any:
		return len(v) > 0
	case map[string]any:
		return len(v) > 0
	}
	return Int(value) != 0
}

// Uniq — непустые строки без повторов, в том же порядке.
func Uniq(values ...string) []string {
	out := make([]string, 0, len(values))
	for _, s := range values {
		if s != "" && !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}

// Decode раскладывает значение JSON в структуру.
func Decode(from, into any) error { return convert(from, into) }
