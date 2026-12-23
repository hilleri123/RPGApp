package core

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
)

// otree — JSON с порядком ключей, как dict у Python: правка на месте оставляет ключ где был,
// новый ключ встаёт в конец. Числа хранятся текстом, как пришли.
type otree struct {
	kind byte // '{', '[' или 0 — скаляр
	obj  []okv
	arr  []*otree
	raw  json.RawMessage
}

type okv struct {
	key string
	val *otree
}

func parseTree(raw []byte) (*otree, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	t, err := readTree(dec)
	if err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("лишнее после JSON")
	}
	return t, nil
}

func readTree(dec *json.Decoder) (*otree, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	switch v := tok.(type) {
	case json.Delim:
		switch v {
		case '{':
			t := &otree{kind: '{', obj: []okv{}}
			for dec.More() {
				kt, err := dec.Token()
				if err != nil {
					return nil, err
				}
				key, _ := kt.(string)
				val, err := readTree(dec)
				if err != nil {
					return nil, err
				}
				t.set(key, val)
			}
			_, err := dec.Token()
			return t, err
		case '[':
			t := &otree{kind: '[', arr: []*otree{}}
			for dec.More() {
				val, err := readTree(dec)
				if err != nil {
					return nil, err
				}
				t.arr = append(t.arr, val)
			}
			_, err := dec.Token()
			return t, err
		}
		return nil, errors.New("неверный JSON")
	case json.Number:
		return &otree{raw: json.RawMessage(v.String())}, nil
	default:
		raw, err := json.Marshal(v)
		return &otree{raw: raw}, err
	}
}

// treeValue — дерево из значения Go (из decodeNumbers или своего).
func treeValue(v any) (*otree, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return parseTree(raw)
}

func (t *otree) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	t.write(&b)
	return b.Bytes(), nil
}

func (t *otree) write(b *bytes.Buffer) {
	switch t.kind {
	case '{':
		b.WriteByte('{')
		for i, kv := range t.obj {
			if i > 0 {
				b.WriteByte(',')
			}
			k, _ := json.Marshal(kv.key)
			b.Write(k)
			b.WriteByte(':')
			kv.val.write(b)
		}
		b.WriteByte('}')
	case '[':
		b.WriteByte('[')
		for i, v := range t.arr {
			if i > 0 {
				b.WriteByte(',')
			}
			v.write(b)
		}
		b.WriteByte(']')
	default:
		b.Write(t.raw)
	}
}

func (t *otree) isObject() bool { return t != nil && t.kind == '{' }
func (t *otree) isNull() bool   { return t == nil || t.kind == 0 && bytes.Equal(t.raw, []byte("null")) }

func (t *otree) get(key string) *otree {
	if !t.isObject() {
		return nil
	}
	for _, kv := range t.obj {
		if kv.key == key {
			return kv.val
		}
	}
	return nil
}

// set — d[key] = val у Python.
func (t *otree) set(key string, val *otree) {
	for i, kv := range t.obj {
		if kv.key == key {
			t.obj[i].val = val
			return
		}
	}
	t.obj = append(t.obj, okv{key, val})
}

// pop — d.pop(key, None).
func (t *otree) pop(key string) {
	for i, kv := range t.obj {
		if kv.key == key {
			t.obj = append(t.obj[:i:i], t.obj[i+1:]...)
			return
		}
	}
}

// value — дерево как значение Go (числа — json.Number).
func (t *otree) value() any {
	raw, _ := t.MarshalJSON()
	var v any
	_ = decodeNumbers(raw, &v)
	return v
}

func emptyObject() *otree { return &otree{kind: '{', obj: []okv{}} }
