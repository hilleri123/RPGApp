package core

import (
	"bytes"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/google/uuid"
)

// problem — одна ошибка разбора тела, как у FastAPI: {"type", "loc", "msg"}.
type problem struct {
	Type string `json:"type"`
	Loc  []any  `json:"loc"`
	Msg  string `json:"msg"`
}

// Body — тело запроса по полям. Знает, какие поля прислали: правка меняет только их
// (exclude_unset у pydantic). Ошибки копит и отдаёт разом, как FastAPI.
type Body struct {
	fields   map[string]json.RawMessage
	problems []problem
	root     *Body // у вложенного объекта ошибки копятся в корне
	loc      []any // путь вложенного объекта: ["body", "scene_exposures", 0]
}

const maxBody = 8 << 20

// ReadBody читает JSON-объект. Не объект — 422.
func ReadBody(r *http.Request) (*Body, error) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxBody))
	if err != nil {
		return nil, err
	}
	return parseBody(raw)
}

// parseBody — то же для уже прочитанного JSON.
func parseBody(raw []byte) (*Body, error) {
	b := &Body{}
	if err := json.Unmarshal(raw, &b.fields); err != nil || b.fields == nil {
		return nil, failure{status: http.StatusUnprocessableEntity, problems: []problem{
			{Type: "model_attributes_type", Loc: []any{"body"}, Msg: "Input should be a valid dictionary or object to extract fields from"},
		}}
	}
	return b, nil
}

// Has — поле прислали (пусть и null).
func (b *Body) Has(name string) bool { _, ok := b.fields[name]; return ok }

func (b *Body) bad(name, kind, msg string) {
	root, loc := b, []any{"body"}
	if b.root != nil {
		root, loc = b.root, slices.Clone(b.loc)
	}
	if name != "" {
		loc = append(loc, name)
	}
	root.problems = append(root.problems, problem{Type: kind, Loc: loc, Msg: msg})
}

func (b *Body) path() []any {
	if b.root != nil {
		return b.loc
	}
	return []any{"body"}
}

func (b *Body) top() *Body {
	if b.root != nil {
		return b.root
	}
	return b
}

// Objects — список вложенных объектов (List[Model] у pydantic); ошибки в них идут с полным путём.
func (b *Body) Objects(name string) []*Body { return b.objectsAs(name, "model_type") }

// AttrObjects — то же, где pydantic зовёт не-объект model_attributes_type (модели с from_attributes).
func (b *Body) AttrObjects(name string) []*Body { return b.objectsAs(name, "model_attributes_type") }

func (b *Body) objectsAs(name, kind string) []*Body {
	raw, ok := b.fields[name]
	if !ok {
		return nil
	}
	var items []json.RawMessage
	if json.Unmarshal(raw, &items) != nil {
		b.bad(name, "list_type", "Input should be a valid list")
		return nil
	}
	out := make([]*Body, 0, len(items))
	for i, item := range items {
		loc := append(slices.Clone(b.path()), name, i)
		sub := &Body{root: b.top(), loc: loc}
		if json.Unmarshal(item, &sub.fields) != nil || sub.fields == nil {
			sub.fields = map[string]json.RawMessage{}
			sub.bad("", kind, "Input should be a valid dictionary or instance of a model")
			continue
		}
		out = append(out, sub)
	}
	return out
}

// Float — число или fallback.
func (b *Body) Float(name string, fallback float64) float64 {
	if f := b.FloatOrNil(name); f != nil {
		return *f
	}
	return fallback
}

// FloatOrNil — число или null.
func (b *Body) FloatOrNil(name string) *float64 {
	raw, ok := b.fields[name]
	if !ok || isNull(raw) {
		return nil
	}
	var v any
	if json.Unmarshal(raw, &v) != nil {
		b.bad(name, "float_type", "Input should be a valid number")
		return nil
	}
	switch x := v.(type) {
	case float64:
		return &x
	case bool:
		f := 0.0
		if x {
			f = 1
		}
		return &f
	case string:
		var f float64
		if json.Unmarshal([]byte(strings.TrimSpace(x)), &f) != nil {
			b.bad(name, "float_parsing", "Input should be a valid number, unable to parse string as a number")
			return nil
		}
		return &f
	}
	b.bad(name, "float_type", "Input should be a valid number")
	return nil
}

// Raw — поле как есть; nil, если не прислали или null.
func (b *Body) Raw(name string) json.RawMessage {
	raw, ok := b.fields[name]
	if !ok || isNull(raw) {
		return nil
	}
	return raw
}

// Err — ошибки разбора, если были.
func (b *Body) Err() error {
	root := b.top()
	if len(root.problems) == 0 {
		return nil
	}
	return failure{status: http.StatusUnprocessableEntity, problems: root.problems}
}

func isNull(raw json.RawMessage) bool { return bytes.Equal(bytes.TrimSpace(raw), []byte("null")) }

// Required отмечает обязательное поле, которого нет.
func (b *Body) Required(name string) {
	if !b.Has(name) {
		b.bad(name, "missing", "Field required")
	}
}

// Str — строка или null. Числа строкой не считаются, как у pydantic.
func (b *Body) Str(name string, nullable bool) *string {
	raw, ok := b.fields[name]
	if !ok {
		return nil
	}
	if isNull(raw) {
		if !nullable {
			b.bad(name, "string_type", "Input should be a valid string")
		}
		return nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		b.bad(name, "string_type", "Input should be a valid string")
		return nil
	}
	return &s
}

// UUID — uuid или null.
func (b *Body) UUID(name string) *uuid.UUID {
	raw, ok := b.fields[name]
	if !ok || isNull(raw) {
		return nil
	}
	var s string
	if json.Unmarshal(raw, &s) != nil {
		b.bad(name, "uuid_type", "UUID input should be a string, bytes or UUID object")
		return nil
	}
	id, err := uuid.Parse(s)
	if err != nil {
		b.bad(name, "uuid_parsing", "Input should be a valid UUID")
		return nil
	}
	return &id
}

// UUIDs — список uuid или null.
func (b *Body) UUIDs(name string) []uuid.UUID {
	raw, ok := b.fields[name]
	if !ok || isNull(raw) {
		return nil
	}
	var items []string
	if json.Unmarshal(raw, &items) != nil {
		b.bad(name, "list_type", "Input should be a valid list")
		return nil
	}
	out := make([]uuid.UUID, 0, len(items))
	for _, s := range items {
		id, err := uuid.Parse(s)
		if err != nil {
			b.bad(name, "uuid_parsing", "Input should be a valid UUID")
			return nil
		}
		out = append(out, id)
	}
	return out
}

// List — список строк, где null не годится (list[str] с умолчанием у pydantic).
func (b *Body) List(name string) []string {
	if b.Has(name) && b.Raw(name) == nil {
		b.bad(name, "list_type", "Input should be a valid list")
		return nil
	}
	return b.Strs(name)
}

// Strs — список строк или null.
func (b *Body) Strs(name string) []string {
	raw, ok := b.fields[name]
	if !ok || isNull(raw) {
		return nil
	}
	var items []json.RawMessage
	if json.Unmarshal(raw, &items) != nil {
		b.bad(name, "list_type", "Input should be a valid list")
		return nil
	}
	// Не строка в списке — ошибка с номером элемента, как у pydantic.
	out, ok := make([]string, 0, len(items)), true
	for i, item := range items {
		var s string
		if isNull(item) || json.Unmarshal(item, &s) != nil {
			root := b.top()
			root.problems = append(root.problems, problem{Type: "string_type",
				Loc: append(slices.Clone(b.path()), name, i), Msg: "Input should be a valid string"})
			ok = false
			continue
		}
		out = append(out, s)
	}
	if !ok {
		return nil
	}
	return out
}

// Int — целое (5, 5.0, "5" и true — как в нестрогом режиме pydantic) или fallback.
func (b *Body) Int(name string, fallback int) int {
	if n := b.number(name, false); n != nil {
		return *n
	}
	return fallback
}

// IntOrNil — целое или null.
func (b *Body) IntOrNil(name string) *int { return b.number(name, true) }

func (b *Body) number(name string, nullable bool) *int {
	raw, ok := b.fields[name]
	if !ok || (nullable && isNull(raw)) {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if dec.Decode(&v) != nil {
		b.bad(name, "int_type", "Input should be a valid integer")
		return nil
	}
	var n json.Number
	switch x := v.(type) {
	case bool:
		out := 0
		if x {
			out = 1
		}
		return &out
	case json.Number:
		n = x
	case string:
		n = json.Number(strings.TrimSpace(x))
	default:
		b.bad(name, "int_type", "Input should be a valid integer")
		return nil
	}
	f, err := n.Float64()
	switch {
	case err != nil:
		b.bad(name, "int_parsing", "Input should be a valid integer, unable to parse string as an integer")
		return nil
	case f != math.Trunc(f):
		b.bad(name, "int_from_float", "Input should be a valid integer, got a number with a fractional part")
		return nil
	case math.Abs(f) > 1<<53:
		b.bad(name, "int_parsing", "Input should be a valid integer")
		return nil
	}
	out := int(f)
	return &out
}

// Bool — да/нет или fallback.
func (b *Body) Bool(name string, fallback bool) bool {
	raw, ok := b.fields[name]
	if !ok {
		return fallback
	}
	var v bool
	if json.Unmarshal(raw, &v) != nil {
		b.bad(name, "bool_parsing", "Input should be a valid boolean")
		return fallback
	}
	return v
}

// LaxBool — bool у pydantic в нестрогом режиме: true/false, 0/1 и строки вроде "yes", "off".
// null и отсутствие — nil.
func (b *Body) LaxBool(name string) *bool {
	raw, ok := b.fields[name]
	if !ok || isNull(raw) {
		return nil
	}
	v, kind := laxBool(raw)
	switch kind {
	case "":
		return &v
	case "bool_parsing":
		b.bad(name, kind, "Input should be a valid boolean, unable to interpret input")
	default:
		b.bad(name, kind, "Input should be a valid boolean")
	}
	return nil
}

// laxBool — значение JSON как bool у pydantic в нестрогом режиме; kind — вид ошибки или "".
func laxBool(raw json.RawMessage) (bool, string) {
	var v any
	_ = json.Unmarshal(raw, &v)
	switch x := v.(type) {
	case bool:
		return x, ""
	case float64:
		switch x {
		case 1:
			return true, ""
		case 0:
			return false, ""
		}
		return false, "bool_parsing"
	case string:
		switch strings.ToLower(x) {
		case "1", "on", "t", "true", "y", "yes":
			return true, ""
		case "0", "off", "f", "false", "n", "no":
			return false, ""
		}
		return false, "bool_parsing"
	}
	return false, "bool_type"
}

// Choice — одно из значений или null.
func (b *Body) Choice(name string, options ...string) *string {
	s := b.Str(name, true)
	if s == nil {
		return nil
	}
	for _, o := range options {
		if *s == o {
			return s
		}
	}
	b.bad(name, "literal_error", "Input should be "+strings.Join(options, " or "))
	return nil
}

// URL — адрес http(s) или null, записанный как его пишет HttpUrl на Python.
func (b *Body) URL(name string) *string {
	s := b.Str(name, true)
	if s == nil {
		return nil
	}
	u, err := url.Parse(*s)
	switch {
	case err != nil || u.Scheme == "" || u.Host == "":
		b.bad(name, "url_parsing", "Input should be a valid URL")
		return nil
	case u.Scheme != "http" && u.Scheme != "https":
		b.bad(name, "url_scheme", "URL scheme should be 'http' or 'https'")
		return nil
	}
	return httpURL(s)
}

// Enum — одно из значений перечисления (Enum у pydantic); null — только если nullable.
func (b *Body) Enum(name string, options []string, nullable bool) *string {
	return b.oneOf(name, options, nullable, "enum")
}

// Literal — то же для Literal[...] у pydantic: отличается только вид ошибки.
func (b *Body) Literal(name string, options []string, nullable bool) *string {
	return b.oneOf(name, options, nullable, "literal_error")
}

func (b *Body) oneOf(name string, options []string, nullable bool, kind string) *string {
	raw, ok := b.fields[name]
	if !ok || (nullable && isNull(raw)) {
		return nil
	}
	var s string
	if json.Unmarshal(raw, &s) == nil && slices.Contains(options, s) {
		return &s
	}
	quoted := make([]string, len(options))
	for i, o := range options {
		quoted[i] = "'" + o + "'"
	}
	msg := "Input should be " + strings.Join(quoted[:len(quoted)-1], ", ") + " or " + quoted[len(quoted)-1]
	b.bad(name, kind, msg)
	return nil
}

// Object — JSON-объект (Dict у pydantic), по умолчанию пустой. Числа остаются как есть.
func (b *Body) Object(name string) map[string]any {
	raw, ok := b.fields[name]
	if !ok {
		return map[string]any{}
	}
	var out map[string]any
	if decodeNumbers(raw, &out) != nil || out == nil {
		b.bad(name, "dict_type", "Input should be a valid dictionary")
		return map[string]any{}
	}
	return out
}
