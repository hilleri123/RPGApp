package core

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"math/big"
	"strings"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

// Наблюдатели стола (observer_manager.py): мастер заводит код наблюдателя, привязывает его к
// сцене или локации и удаляет. Список лежит в документе Redis; Python пересобирает его моделью
// Observer целиком — Go тоже.

const (
	observerAlphabet = "23456789ABCDEFGHJKMNPQRSTUVWXYZ" // без 0/O и 1/I/L
	observerCodeLen  = 6
)

// observer — scheme.Observer: code, scene_id, location_id.
type observer struct {
	Code       string     `json:"code"`
	SceneID    *uuid.UUID `json:"scene_id"`
	LocationID *uuid.UUID `json:"location_id"`
}

// normCode — _norm_code: без пробелов по краям, заглавными, без дефисов и пробелов внутри.
func normCode(code string) string {
	code = strings.ToUpper(pyStrip(code))
	return strings.NewReplacer("-", "", " ", "").Replace(code)
}

// readObserver — Observer из JSON; false — разбирать сомнительно.
func readObserver(raw json.RawMessage) (observer, bool) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || fields == nil {
		return observer{}, false
	}
	var o observer
	code, has := fields["code"]
	if !has || isNull(code) || json.Unmarshal(code, &o.Code) != nil {
		return observer{}, false
	}
	for key, target := range map[string]**uuid.UUID{"scene_id": &o.SceneID, "location_id": &o.LocationID} {
		v, has := fields[key]
		if !has || isNull(v) {
			continue
		}
		var s string
		if json.Unmarshal(v, &s) != nil {
			return observer{}, false
		}
		id, err := uuid.Parse(s)
		if err != nil {
			return observer{}, false
		}
		*target = &id
	}
	return o, true
}

func (s *Server) loadObservers(ctx context.Context, w *liveWorld) ([]observer, error) {
	text, err := s.Redis.Do(ctx, "JSON.GET", sessionKey(w.session, w.launched), ".observers").Text()
	if errors.Is(err, redis.Nil) {
		return []observer{}, nil
	}
	if err != nil {
		return nil, err
	}
	var list []json.RawMessage
	if err := json.Unmarshal([]byte(text), &list); err != nil {
		return nil, err
	}
	out := make([]observer, 0, len(list))
	for _, raw := range list {
		o, ok := readObserver(raw)
		if !ok {
			return nil, errors.New("наблюдатель в документе не по модели")
		}
		out = append(out, o)
	}
	return out, nil
}

func (s *Server) saveObservers(ctx context.Context, w *liveWorld, list []observer) error {
	body, err := json.Marshal(list)
	if err != nil {
		return err
	}
	return s.Redis.Do(ctx, "JSON.SET", sessionKey(w.session, w.launched), ".observers", string(body)).Err()
}

func newObserverCode(taken []observer) (string, error) {
	for range 30 {
		var b strings.Builder
		for range observerCodeLen {
			n, err := rand.Int(rand.Reader, big.NewInt(int64(len(observerAlphabet))))
			if err != nil {
				return "", err
			}
			b.WriteByte(observerAlphabet[n.Int64()])
		}
		code, free := b.String(), true
		for _, o := range taken {
			if normCode(o.Code) == code {
				free = false
				break
			}
		}
		if free {
			return code, nil
		}
	}
	return "", errors.New("cannot generate unique observer code (too many collisions)")
}

func parseObserverAction(b *Body) (wsAction, bool) {
	role, kind, ok := actionBase(b)
	if !ok || role != "master" {
		return wsAction{}, false
	}
	var run func(ctx context.Context, s *Server, w *liveWorld, list []observer) ([]observer, bool, error)
	switch kind {
	case "create_observer":
		run = func(ctx context.Context, s *Server, w *liveWorld, list []observer) ([]observer, bool, error) {
			code, err := newObserverCode(list)
			if err != nil {
				return nil, false, err
			}
			return append(list, observer{Code: code}), true, nil
		}
	case "update_observer":
		raw := b.Raw("observer")
		if raw == nil {
			return wsAction{}, false
		}
		want, okO := readObserver(raw)
		if !okO {
			return wsAction{}, false
		}
		run = func(ctx context.Context, s *Server, w *liveWorld, list []observer) ([]observer, bool, error) {
			code := normCode(want.Code)
			for i := range list {
				if normCode(list[i].Code) != code {
					continue
				}
				// Простая политика: прислали None — сброс.
				changed := !sameOptID(list[i].SceneID, want.SceneID) || !sameOptID(list[i].LocationID, want.LocationID)
				list[i].SceneID, list[i].LocationID = want.SceneID, want.LocationID
				return list, changed, nil
			}
			return nil, false, nil
		}
	case "delete_observer":
		code, okC := reqStr(b, "code")
		if !okC {
			return wsAction{}, false
		}
		run = func(ctx context.Context, s *Server, w *liveWorld, list []observer) ([]observer, bool, error) {
			kept := []observer{}
			for _, o := range list {
				if normCode(o.Code) != normCode(code) {
					kept = append(kept, o)
				}
			}
			return kept, len(kept) != len(list), nil
		}
	default:
		return wsAction{}, false
	}
	if b.Err() != nil {
		return wsAction{}, false
	}
	return wsAction{role: "master", kind: kind, fields: []string{"observers"},
		run: func(ctx context.Context, s *Server, w *liveWorld, _ User) (bool, error) {
			list, err := s.loadObservers(ctx, w)
			if err != nil {
				return false, err
			}
			next, changed, err := run(ctx, s, w, list)
			if err != nil || !changed {
				return false, err
			}
			return true, s.saveObservers(ctx, w, next)
		}}, true
}

func sameOptID(a, b *uuid.UUID) bool {
	return a == nil && b == nil || a != nil && b != nil && *a == *b
}
