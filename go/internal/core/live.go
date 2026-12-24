package core

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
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
	if s.NoPython {
		s.changedAlone(ctx, scenario, fields, deleted)
		return
	}
	body, _ := json.Marshal(map[string]any{"scenario_id": scenario, "fields": fields, "deleted_id": deleted})
	if err := s.Redis.Publish(ctx, ScenarioChanged, body).Err(); err != nil && !errors.Is(err, context.Canceled) {
		// Сами объекты дойдут журналом; без сигнала отстанут только подсцены и рассылки.
		s.Log.Warn("не удалось оповестить столы о правке", "scenario", scenario, "err", err)
	}
}

// changedAlone — правка запущенного сценария без Python (notify_session_snapshot_entity_change):
// стол прибирается после правки и получает пакеты по полям без журнала.
func (s *Server) changedAlone(ctx context.Context, scenario uuid.UUID, fields []string, deleted *uuid.UUID) {
	rows, err := s.DB.Query(ctx, `SELECT id FROM game_session WHERE scenario_id = $1 AND is_active`, scenario)
	if err != nil {
		return
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return
	}
	for _, id := range ids {
		s.changes.markDirty(id)
		extra, err := s.tableAfterEdit(ctx, id, fields, deleted)
		if err != nil {
			s.Log.Warn("нет у Go: стол после правки сценария", "session", id, "fields", fields, "deleted", deleted,
				"reason", err.Error())
		}
		// Сами объекты уходят журналом; остальное — прежним пакетом, наблюдателям ничего.
		rest := []string{}
		for _, f := range append(slices.Clone(fields), extra...) {
			if !journalFields[f] && !slices.Contains(rest, f) {
				rest = append(rest, f)
			}
		}
		if len(rest) > 0 {
			s.pushPackets(ctx, id.String(), rest)
		}
	}
}

// tableAfterEdit — notify_session_snapshot_entity_change в очереди стола: удалённый объект уходит
// из сцен, у сцен появляются подсцены новых подлокаций, рассылки получают свежие заметки.
func (s *Server) tableAfterEdit(ctx context.Context, session uuid.UUID, fields []string, deleted *uuid.UUID) ([]string, error) {
	locations, notes := slices.Contains(fields, "locations"), slices.Contains(fields, "notes")
	if deleted == nil && !locations && !notes {
		return nil, nil
	}
	ctx = context.WithoutCancel(ctx)
	release, err := s.tableQueue(ctx, session)
	if err != nil {
		return nil, err
	}
	defer release()
	w, err := s.loadLive(ctx, session)
	if err != nil || w == nil {
		return nil, err
	}
	var extra []string
	if deleted != nil || locations {
		if !w.scenesStored {
			return nil, errors.New("сцены ещё в документе")
		}
		created := false
		changed, err := s.runScenes(ctx, w, func(ctx context.Context, sw *sceneWork) (bool, error) {
			forgot := false
			if deleted != nil {
				forgot = sw.forget(*deleted)
			}
			if !locations {
				return forgot, nil
			}
			made, err := sw.syncSubscenes(ctx)
			created = made
			return forgot || made, err
		}, &[]string{})
		if err != nil {
			return nil, err
		}
		if changed && created {
			extra = append(extra, "scenes")
		}
	}
	if notes {
		doc, err := s.loadNotesDoc(ctx, w)
		if err != nil {
			return extra, err
		}
		if err := s.syncDispatchesAfterEdit(ctx, w, doc, nil, time.Now().UTC()); err != nil {
			return extra, err
		}
		if err := s.saveNotesDoc(ctx, w, doc); err != nil {
			return extra, err
		}
		for _, f := range []string{"dispatches", "notifications"} {
			if doc.dirty[f] {
				extra = append(extra, f)
			}
		}
	}
	return extra, nil
}

// notInPlay — assert_not_in_play: не удалить локацию открытой сцены и персонажа, за которого играют.
func (s *Server) notInPlay(ctx context.Context, sc Scenario, location, character *uuid.UUID) error {
	if !sc.IsSnapshot {
		return nil
	}
	rows, err := s.DB.Query(ctx, `SELECT id FROM game_session WHERE scenario_id = $1 AND is_active IS TRUE`, sc.ID)
	if err != nil {
		return err
	}
	sessions, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return err
	}
	for _, sid := range sessions {
		w, err := s.loadLive(ctx, sid)
		if err != nil {
			return err
		}
		if w == nil {
			continue
		}
		if location != nil {
			for _, scene := range w.scenes {
				id, ok := pyUUID(scene["location_id"])
				// Пустую подсцену стол завёл сам вслед за подлокацией: она уйдёт вместе с ней.
				if ok && id == *location && (truthy(scene["in_top_row"]) || truthy(scene["character_ids"])) {
					return failure{status: http.StatusBadRequest, detail: "На этой локации открыта сцена. Сначала закройте сцену."}
				}
			}
		}
		if character != nil {
			for _, p := range w.players {
				if p.characterID != nil && *p.characterID == *character {
					return failure{status: http.StatusBadRequest, detail: "За этого персонажа сейчас играют. Сначала дайте игроку другого."}
				}
			}
		}
	}
	return nil
}
