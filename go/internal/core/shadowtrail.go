package core

import (
	"encoding/json"
	"sort"
	"sync"
	"time"
)

// Сверка идёт после Python: Go читает стол, получив пакет, а стол к этому времени мог уже
// измениться следующим действием. Тогда Go собрал не то, что Python, но то, что Python пришлёт
// следующим пакетом. Поэтому сокет помнит последние пакеты Python, и расхождение проверяется по
// ним: совпало с более поздним — Go прочёл стол позже, это не ошибка.

const (
	trailSize = 32
	// trailWait — сколько ждать следующих пакетов, прежде чем назвать расхождение ошибкой.
	trailWait = 1500 * time.Millisecond
)

type trailMsg struct {
	seq int
	raw []byte
}

// shadowTrail — последние оболочки и пакеты Python одного сокета.
type shadowTrail struct {
	mu   sync.Mutex
	seq  int
	msgs []trailMsg
}

func (t *shadowTrail) push(raw []byte) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.seq++
	t.msgs = append(t.msgs, trailMsg{t.seq, raw})
	if len(t.msgs) > trailSize {
		t.msgs = t.msgs[len(t.msgs)-trailSize:]
	}
	return t.seq
}

func (t *shadowTrail) after(seq int) [][]byte {
	t.mu.Lock()
	defer t.mu.Unlock()
	var out [][]byte
	for _, m := range t.msgs {
		if m.seq > seq {
			out = append(out, m.raw)
		}
	}
	return out
}

// differentKeys — верхние ключи, где собранное Go расходится с Python.
func differentKeys(ours, theirs map[string]any) []string {
	var out []string
	for k, v := range ours {
		if w, ok := theirs[k]; !ok || firstDiff(v, w, "") != "" {
			out = append(out, k)
		}
	}
	for k := range theirs {
		if _, ok := ours[k]; !ok {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// laterMatch — каждое расходящееся поле Go равно этому полю в каком-то более позднем пакете Python.
func (t *shadowTrail) laterMatch(seq int, ours map[string]any, keys []string) bool {
	if t == nil || len(keys) == 0 {
		return false
	}
	later := t.after(seq)
	for _, k := range keys {
		want, ok := ours[k]
		if !ok {
			return false
		}
		found := false
		for _, raw := range later {
			var msg map[string]any
			if json.Unmarshal(raw, &msg) != nil {
				continue
			}
			if v, ok := msg[k]; ok && carries(msg, k) && firstDiff(want, v, "") == "" {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// carries — пакет Python несёт это поле, а не значение по умолчанию. Пакет наблюдателя пишет все
// ключи всегда, и пустой там ключ — не прочитанный стол: оболочка не кладёт очередь и плеер, пакет
// кладёт вид, только если поля его касаются, и показ, только если он в полях.
func carries(msg map[string]any, key string) bool {
	switch msg["msg_type"] {
	case "observer_init":
		return key != "audio_queue" && key != "audio_player"
	case "observer_update":
		fields := map[string]bool{}
		for _, f := range asList(msg["fields"]) {
			if name, ok := f.(string); ok {
				fields[name] = true
			}
		}
		switch key {
		case "location", "locations", "scenes", "audio_queue":
			return fields["observers"] || fields["scenes"] || fields["locations"]
		case "presented_entity":
			return fields["presented_entity"]
		}
		return false
	}
	return true
}
