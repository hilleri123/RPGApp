package core

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

// Очередь стола — та же блокировка в Redis, что у ядра на Python (managers/session/locks.py):
// пока переезд идёт, писать в идущую игру могут оба, и друг друга они ждут.
const (
	lockTTL  = 10 * time.Second
	lockWait = lockTTL + 2*time.Second
	lockPoll = 20 * time.Millisecond
)

var releaseIfMine = redis.NewScript(`
if redis.call('get', KEYS[1]) == ARGV[1] then
    return redis.call('del', KEYS[1])
end
return 0
`)

var tableBusy = failure{status: http.StatusServiceUnavailable, detail: "За столом сейчас много действий. Повторите через пару секунд."}

// LiveQueue встаёт в очередь каждой идущей игры этих сценариев. Заготовка и мир без игры
// проходят сразу. Правка запущенного сценария по HTTP иначе записала бы поверх урона то,
// что прочитала до него. Звать до первой записи; release — после последней.
func (s *Server) LiveQueue(ctx context.Context, scenarios ...uuid.UUID) (release func(), err error) {
	keys, err := s.sessionKeys(ctx, scenarios)
	if err != nil || len(keys) == 0 {
		return func() {}, err
	}
	var held []string
	token := uuid.NewString()
	release = func() {
		// Своя блокировка истечёт и сама, но держать стол лишние секунды незачем.
		done, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		for _, key := range held {
			if err := releaseIfMine.Run(done, s.Redis, []string{key}, token).Err(); err != nil {
				s.Log.Warn("не удалось снять блокировку стола", "key", key, "err", err)
			}
		}
	}
	for _, key := range keys {
		if err := s.lock(ctx, "lock:"+key, token); err != nil {
			release()
			return func() {}, err
		}
		held = append(held, "lock:"+key)
	}
	return release, nil
}

func (s *Server) lock(ctx context.Context, key, token string) error {
	deadline := time.Now().Add(lockWait)
	for {
		ok, err := s.Redis.SetNX(ctx, key, token, lockTTL).Result()
		if err != nil {
			return err
		}
		if ok {
			return nil
		}
		if time.Now().After(deadline) {
			return tableBusy
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(lockPoll):
		}
	}
}

// sessionKeys — ключи идущих игр в Redis. Общий порядок: двое не возьмут две очереди навстречу друг другу.
func (s *Server) sessionKeys(ctx context.Context, scenarios []uuid.UUID) ([]string, error) {
	if len(scenarios) == 0 {
		return nil, nil
	}
	rows, err := s.DB.Query(ctx, `
		SELECT id, launched_scenario_id FROM game_session
		WHERE is_active AND (scenario_id = ANY($1) OR launched_scenario_id = ANY($1))`, scenarios)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var keys []string
	for rows.Next() {
		var id uuid.UUID
		var launched *uuid.UUID
		if err := rows.Scan(&id, &launched); err != nil {
			return nil, err
		}
		if launched != nil {
			keys = append(keys, "launched:"+launched.String())
		} else {
			keys = append(keys, "session:"+id.String())
		}
	}
	slices.Sort(keys)
	return slices.Compact(keys), rows.Err()
}

// ScenarioChanged — канал, по которому ядро на Python узнаёт о правке запущенного сценария
// и разносит её своим столам: подсцены, рассылки, списки без журнала. Уйдёт вместе с Python.
const ScenarioChanged = "core:scenario_changed"

// Changed сообщает идущим играм, что в запущенном сценарии поменялись эти поля.
// Звать после коммита и после того, как очередь стола отпущена.
func (s *Server) Changed(ctx context.Context, scenario uuid.UUID, fields []string, deleted *uuid.UUID) {
	if len(fields) == 0 || s.Redis == nil {
		return
	}
	body, _ := json.Marshal(map[string]any{"scenario_id": scenario, "fields": fields, "deleted_id": deleted})
	if err := s.Redis.Publish(ctx, ScenarioChanged, body).Err(); err != nil && !errors.Is(err, context.Canceled) {
		// Сами объекты дойдут журналом; без сигнала отстанут только подсцены и рассылки.
		s.Log.Warn("не удалось оповестить столы о правке", "scenario", scenario, "err", err)
	}
}
