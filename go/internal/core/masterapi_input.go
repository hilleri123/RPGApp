package core

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
)

// Тело правки в API мастера — модели Fields и Patch из app/api_v1/app.py: все поля
// необязательны, лишнее поле — ошибка, а переданное (пусть и null) отличается от непереданного.

// apiFieldOrder — поля Fields в порядке объявления: так их перебирает model_dump.
var apiFieldOrder = []string{"name", "tags", "data", "description_for_master", "description_for_players", "story",
	"short_desc", "text", "parent_note_id", "sort_order", "parent_location_id", "is_start", "owner", "location_id",
	"order_num", "npc_ids", "item_ids"}

type apiOwner struct {
	kind string
	id   uuid.UUID
}

// apiFields — переданные поля: string, []string, map[string]any, uuid.UUID, []uuid.UUID, int,
// bool, *apiOwner; null — nil.
type apiFields struct {
	order      []string
	vals       map[string]any
	version    *string
	addTags    []string
	removeTags []string
}

func (f *apiFields) has(name string) bool { _, ok := f.vals[name]; return ok }

func (f *apiFields) uuids(name string) []uuid.UUID {
	ids, _ := f.vals[name].([]uuid.UUID)
	return ids
}

// jsonKeys — ключи объекта JSON в порядке первого появления.
func jsonKeys(raw []byte) []string {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil
	}
	var keys []string
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return keys
		}
		key, _ := t.(string)
		if !slices.Contains(keys, key) {
			keys = append(keys, key)
		}
		var skip json.RawMessage
		if dec.Decode(&skip) != nil {
			return keys
		}
	}
	return keys
}

// apiBody — тело, как его читает FastAPI ещё до проверки токена: JSON разбирается, если тип
// json или не указан, и испорченный JSON — сразу 422. Иначе тело — байты, и модель их не примет.
type apiBody struct {
	raw    []byte
	opaque bool // не JSON
}

func readAPIBody(r *http.Request) (apiBody, error) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxBody))
	if err != nil {
		return apiBody{}, err
	}
	b := apiBody{raw: raw}
	if len(raw) == 0 {
		return b, nil
	}
	if ct := r.Header.Get("Content-Type"); ct != "" {
		media, _, _ := mime.ParseMediaType(ct)
		main, sub, _ := strings.Cut(strings.ToLower(media), "/")
		if media == "" {
			main, sub, _ = strings.Cut(strings.ToLower(strings.TrimSpace(strings.Split(ct, ";")[0])), "/")
		}
		if main != "application" || (sub != "json" && !strings.HasSuffix(sub, "+json")) {
			b.opaque = true
			return b, nil
		}
	}
	var v any
	err = json.Unmarshal(raw, &v)
	var syntax *json.SyntaxError
	if errors.As(err, &syntax) {
		at := int(syntax.Offset)
		if !strings.Contains(syntax.Error(), "unexpected end") && at > 0 {
			at-- // Python показывает сам неверный знак, Go — сколько прочёл
		}
		at = min(at, len(raw))
		return b, failure{status: http.StatusUnprocessableEntity, problems: []problem{
			{Type: "json_invalid", Loc: []any{"body", utf8.RuneCount(raw[:at])}, Msg: "JSON decode error"}}}
	}
	return b, nil
}

// model — тело-модель или ошибка «нет тела» / «не объект».
func (in *apiInput) model(body apiBody) *Body {
	if body.opaque {
		in.problems = append(in.problems, problem{Type: "model_attributes_type", Loc: []any{"body"},
			Msg: "Input should be a valid dictionary or object to extract fields from"})
		return nil
	}
	b, err := modelBody(body.raw)
	if err != nil {
		in.body(nil, err)
		return nil
	}
	return b
}

// fields читает тело модели Fields (patch — Patch). Ошибки копятся в in.
func (in *apiInput) fields(body apiBody, patch bool) *apiFields {
	f := &apiFields{vals: map[string]any{}, addTags: []string{}, removeTags: []string{}}
	raw := body.raw
	b := in.model(body)
	if b == nil {
		return f
	}
	for _, name := range apiFieldOrder {
		if !b.Has(name) {
			continue
		}
		var v any
		ok := true
		switch name {
		case "name":
			if s := b.Str(name, true); s != nil {
				if utf8.RuneCountInString(*s) > 300 {
					b.bad(name, "string_too_long", "String should have at most 300 characters")
					ok = false
				}
				v = *s
			}
		case "tags":
			if t := b.Strs(name); t != nil {
				v = t
			}
		case "data":
			if raw := b.Raw(name); raw != nil {
				var m map[string]any
				if decodeNumbers(raw, &m) != nil || m == nil {
					b.bad(name, "dict_type", "Input should be a valid dictionary")
					ok = false
				} else {
					v = m
				}
			}
		case "parent_note_id", "parent_location_id", "location_id":
			if id := b.UUID(name); id != nil {
				v = *id
			}
		case "sort_order", "order_num":
			if n := b.IntOrNil(name); n != nil {
				v = *n
			}
		case "is_start":
			if x := b.LaxBool(name); x != nil {
				v = *x
			}
		case "owner":
			v = apiOwnerOf(b)
		case "npc_ids", "item_ids":
			if ids := apiUUIDList(b, name); ids != nil {
				v = ids
			}
		default:
			if s := b.Str(name, true); s != nil {
				v = *s
			}
		}
		if ok && (v != nil || isNull(b.fields[name])) {
			f.order = append(f.order, name)
			f.vals[name] = v
		}
	}
	extra := []string{}
	known := apiFieldOrder
	if patch {
		f.version = b.Str("version", true)
		if b.Has("add_tags") {
			f.addTags = orEmptyStrings(b.List("add_tags"))
		}
		if b.Has("remove_tags") {
			f.removeTags = orEmptyStrings(b.List("remove_tags"))
		}
		known = append(slices.Clone(known), "version", "add_tags", "remove_tags")
	}
	for _, key := range jsonKeys(raw) {
		if !slices.Contains(known, key) {
			extra = append(extra, key)
		}
	}
	for _, key := range extra {
		b.bad(key, "extra_forbidden", "Extra inputs are not permitted")
	}
	in.body(b, nil)
	return f
}

// apiOwnerOf — вложенная модель Owner: kind и id.
func apiOwnerOf(b *Body) any {
	raw := b.Raw("owner")
	if raw == nil {
		return nil
	}
	sub := &Body{root: b.top(), loc: append(slices.Clone(b.path()), "owner")}
	if json.Unmarshal(raw, &sub.fields) != nil || sub.fields == nil {
		sub.fields = map[string]json.RawMessage{}
		sub.bad("", "model_attributes_type", "Input should be a valid dictionary or object to extract fields from")
		return nil
	}
	before := len(b.top().problems)
	sub.Required("kind")
	kind := sub.Literal("kind", []string{"characters", "npcs"}, false)
	sub.Required("id")
	var id *uuid.UUID
	if raw, ok := sub.fields["id"]; ok {
		if isNull(raw) {
			sub.bad("id", "uuid_type", "UUID input should be a string, bytes or UUID object")
		} else {
			id = sub.UUID("id")
		}
	}
	if len(b.top().problems) > before || kind == nil || id == nil {
		return nil
	}
	return &apiOwner{kind: *kind, id: *id}
}

// apiUUIDList — list[UUID] или null; ошибка — с номером элемента.
func apiUUIDList(b *Body, name string) []uuid.UUID {
	raw := b.Raw(name)
	if raw == nil {
		return nil
	}
	var items []json.RawMessage
	if json.Unmarshal(raw, &items) != nil {
		b.bad(name, "list_type", "Input should be a valid list")
		return nil
	}
	out := []uuid.UUID{}
	ok := true
	root := b.top()
	for i, item := range items {
		var s string
		if json.Unmarshal(item, &s) != nil {
			root.problems = append(root.problems, problem{Type: "uuid_type", Loc: append(slices.Clone(b.path()), name, i),
				Msg: "UUID input should be a string, bytes or UUID object"})
			ok = false
			continue
		}
		id, err := uuid.Parse(s)
		if err != nil {
			root.problems = append(root.problems, problem{Type: "uuid_parsing", Loc: append(slices.Clone(b.path()), name, i),
				Msg: "Input should be a valid UUID"})
			ok = false
			continue
		}
		out = append(out, id)
	}
	if !ok {
		return nil
	}
	return out
}

// uploadedFile — файл из формы (UploadFile = File(...)); nil — не прислали. Испорченная форма — 400.
func uploadedFile(r *http.Request, name string) (*multipart.FileHeader, error) {
	if !strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/") {
		return nil, nil
	}
	if err := r.ParseMultipartForm(maxUpload); err != nil {
		return nil, failure{status: http.StatusBadRequest, detail: "There was an error parsing the body"}
	}
	if list := r.MultipartForm.File[name]; len(list) > 0 {
		return list[0], nil
	}
	return nil, nil
}
