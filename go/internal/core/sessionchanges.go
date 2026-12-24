package core

import (
	"bytes"
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Доставка object_changes (services/change_scheduler.py). Сокеты стола держит Go, поэтому и журнал
// им читает он: раз в такт берёт новые строки object_change, пересобирает зоны тех столов, что
// изменились, и шлёт каждому сокету id и версии из его зоны. Python для таких сокетов только
// двигает курсор: его сокет открыт с заголовком changesHeader.

// ZonesDirty — канал, по которому Python сообщает о правке стола (scheduler.mark_dirty): зоны пересобрать.
const ZonesDirty = "core:zones_dirty"

// changesHeader — сокет к Python открыт за сокетом Go, object_changes ему шлёт Go.
const changesHeader = "X-Core-Changes"

const (
	changeTick = 100 * time.Millisecond
	// Номер строки выдаётся до фиксации транзакции: 5 может появиться позже 6. Пропуск ждём столько.
	changeGapWait  = 10 * time.Second
	changeGapLimit = 1000
	changeBatch    = 500
)

// Таблицы сущностей сценария: только они, появившись, ещё не лежат ни в одной зоне.
var entityTypes = map[string]bool{"player_character": true, "npc": true, "game_item": true, "location": true,
	"obstacle": true, "note": true, "story_beat": true, "inventory": true}

// changeWatch — один сокет: с какого номера журнала ему ещё не отправлено.
type changeWatch struct {
	pipe    *sessionPipe
	session uuid.UUID
	user    uuid.UUID
	master  bool
	cursor  int64
	// ready — Python уже прислал оболочку. Раньше неё клиенту изменения слать нельзя: он ещё
	// не знает стола. Строки ждут в журнале, курсор стоит. Зону до того пересоберёт /visible.
	ready bool
}

type changeHub struct {
	mu      sync.Mutex
	watches map[*changeWatch]bool
	dirty   map[uuid.UUID]bool
	top     int64
	gaps    map[int64]time.Time
}

func (h *changeHub) add(w *changeWatch) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.watches == nil {
		h.watches = map[*changeWatch]bool{}
	}
	h.watches[w] = true
}

func (h *changeHub) remove(w *changeWatch) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.watches, w)
}

func (h *changeHub) markReady(w *changeWatch) {
	h.mu.Lock()
	defer h.mu.Unlock()
	w.ready = true
}

func (h *changeHub) markDirty(session uuid.UUID) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.dirty == nil {
		h.dirty = map[uuid.UUID]bool{}
	}
	h.dirty[session] = true
}

// noteGaps — _note_gaps: запомнить пропущенные номера и вернуть те, что нашлись с опозданием.
func (h *changeHub) noteGaps(ids []int64, now time.Time) map[int64]bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.gaps == nil {
		h.gaps = map[int64]time.Time{}
	}
	late := map[int64]bool{}
	for _, id := range ids {
		if _, ok := h.gaps[id]; ok {
			late[id] = true
			delete(h.gaps, id)
		}
	}
	for id, deadline := range h.gaps {
		if deadline.Before(now) {
			delete(h.gaps, id)
		}
	}
	var top int64
	got := make(map[int64]bool, len(ids))
	for _, id := range ids {
		got[id] = true
		top = max(top, id)
	}
	if h.top > 0 && top-h.top > 0 && top-h.top <= changeGapLimit {
		for id := h.top + 1; id < top; id++ {
			if !got[id] {
				h.gaps[id] = now.Add(changeGapWait)
			}
		}
	}
	h.top = max(h.top, top)
	return late
}

type changeRow struct {
	id         int64
	objectType string
	objectID   uuid.UUID
	version    int
	op         string
	changedAt  time.Time
	session    *uuid.UUID
}

type changeOut struct {
	ObjectType string `json:"object_type"`
	ObjectID   string `json:"object_id"`
	Version    int    `json:"version"`
	Op         string `json:"op"`
	ChangedAt  string `json:"changed_at"`
}

// pyAwareIso — isoformat() времени с поясом UTC, как его отдаёт asyncpg.
func pyAwareIso(t time.Time) string {
	return pyIsoformat(t.UTC()) + "+00:00"
}

// changeLoop — _loop: такт за тактом до конца ctx.
func (s *Server) changeLoop(ctx context.Context) {
	t := time.NewTicker(changeTick)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		// Пересборка зоны сама пишет в журнал, что появилось и ушло: отправляем это сразу.
		rebuilt, err := s.changeTick(ctx)
		if err == nil && rebuilt {
			_, err = s.changeTick(ctx)
		}
		if err != nil && ctx.Err() == nil {
			s.Log.Warn("журнал стола не разослан", "err", err)
		}
	}
}

// changeTick — tick: один проход. true — пересобраны зоны, в журнале могли появиться новые строки.
func (s *Server) changeTick(ctx context.Context) (bool, error) {
	h := &s.changes
	h.mu.Lock()
	// Сокет, которому Python ещё не прислал оболочку, курсор не держит: иначе за ним встали бы все.
	watches := make([]*changeWatch, 0, len(h.watches))
	floor := int64(-1)
	for w := range h.watches {
		if !w.ready {
			continue
		}
		watches = append(watches, w)
		if floor < 0 || w.cursor < floor {
			floor = w.cursor
		}
	}
	if len(watches) == 0 {
		h.dirty = nil
		h.mu.Unlock()
		return false, nil
	}
	gaps := make([]int64, 0, len(h.gaps))
	for id := range h.gaps {
		gaps = append(gaps, id)
	}
	h.mu.Unlock()

	rows, err := s.DB.Query(ctx, `SELECT id, object_type, object_id, version, op, changed_at, session_id
		FROM object_change WHERE id > $1 OR id = ANY($2) ORDER BY id LIMIT $3`, floor, gaps, changeBatch)
	if err != nil {
		return false, err
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (changeRow, error) {
		var c changeRow
		err := r.Scan(&c.id, &c.objectType, &c.objectID, &c.version, &c.op, &c.changedAt, &c.session)
		return c, err
	})
	if err != nil {
		return false, err
	}
	ids := make([]int64, len(list))
	for i, c := range list {
		ids[i] = c.id
	}
	late := h.noteGaps(ids, time.Now())

	h.mu.Lock()
	pending := h.dirty
	h.dirty = nil
	h.mu.Unlock()
	if len(list) == 0 && len(pending) == 0 {
		return false, nil
	}

	// inventory_changed и entities_created: gone/appeared пишет сама пересборка, на них не отвечаем.
	moved := false
	for _, c := range list {
		if c.op == "gone" || c.op == "appeared" {
			continue
		}
		if c.objectType == "inventory" || entityTypes[c.objectType] && c.version == 1 {
			moved = true
		}
	}
	rebuilt := false
	worlds := map[uuid.UUID]*liveWorld{}
	done := map[[2]uuid.UUID]bool{}
	for _, w := range watches {
		key := [2]uuid.UUID{w.session, w.user}
		if done[key] || !moved && !pending[w.session] {
			continue
		}
		done[key] = true
		world, ok := worlds[w.session]
		if !ok {
			if world, err = s.loadLive(ctx, w.session); err != nil {
				return rebuilt, err
			}
			worlds[w.session] = world
		}
		if world == nil {
			continue
		}
		if err := s.rebuildZone(ctx, world, w.user, w.master); err != nil {
			return rebuilt, err
		}
		rebuilt = true
	}
	if len(list) == 0 {
		return rebuilt, nil
	}
	newest := list[len(list)-1].id

	zones := map[[2]uuid.UUID]map[objKey]bool{}
	for _, w := range watches {
		h.mu.Lock()
		if !h.watches[w] {
			h.mu.Unlock()
			continue
		}
		cursor := w.cursor
		w.cursor = max(w.cursor, newest)
		h.mu.Unlock()

		var mine []changeRow
		for _, c := range list {
			if c.id > cursor || late[c.id] {
				mine = append(mine, c)
			}
		}
		if len(mine) == 0 {
			continue
		}
		key := [2]uuid.UUID{w.session, w.user}
		zone, ok := zones[key]
		if !ok {
			if zone, err = s.zone(ctx, w.session, w.user); err != nil {
				return rebuilt, err
			}
			zones[key] = zone
		}
		batch := []changeOut{}
		for _, c := range mine {
			in := zone[objKey{c.objectType, c.objectID}]
			if c.op == "gone" {
				// gone пишет пересборка одного человека, а чьей — в строке нет. Объект в моей зоне — ушёл не от меня.
				if c.session == nil || *c.session != w.session || in {
					continue
				}
			} else if !in {
				continue
			}
			batch = append(batch, changeOut{c.objectType, c.objectID.String(), c.version, c.op, pyAwareIso(c.changedAt)})
		}
		if len(batch) == 0 {
			continue
		}
		raw, _ := json.Marshal(struct {
			MsgType   string      `json:"msg_type"`
			SessionID string      `json:"session_id"`
			Changes   []changeOut `json:"changes"`
		}{"object_changes", w.session.String(), batch})
		_ = w.pipe.client.write(raw)
	}
	return rebuilt, nil
}

// watchChanges — сокет, которому журнал шлёт Go: зона пересобрана, курсор взят до оболочки Python.
// nil — стол Go не разобрал, изменения шлёт Python, как раньше.
func (s *Server) watchChanges(ctx context.Context, p *sessionPipe) *changeWatch {
	session, err := uuid.Parse(p.session)
	if err != nil || p.session != session.String() {
		return nil
	}
	world, err := s.loadLive(ctx, session)
	if err != nil || world == nil {
		return nil
	}
	master := world.master == p.user.ID
	if !master && !world.isPlayer(p.user.ID) {
		return nil
	}
	// Python пересобирает зону при подключении и курсор берёт после: иначе всё, что вошло в зону,
	// пришло бы клиенту ещё раз сверх /visible. Здесь так же, до того как Python откроет стол.
	if err := s.rebuildZone(ctx, world, p.user.ID, master); err != nil {
		s.Log.Warn("зона не пересобрана, журнал шлёт Python", "session", p.session, "err", err)
		return nil
	}
	var cursor int64
	if err := s.DB.QueryRow(ctx, `SELECT coalesce(max(id), 0) FROM object_change`).Scan(&cursor); err != nil {
		return nil
	}
	w := &changeWatch{pipe: p, session: session, user: p.user.ID, master: master, cursor: cursor}
	s.changes.add(w)
	return w
}

// isObjectChanges — пакет журнала от Python. Сокету, которому журнал шлёт Go, он не нужен.
func isObjectChanges(raw []byte) bool {
	head := raw[:min(len(raw), 64)]
	return bytes.Contains(head, []byte(`"msg_type":"object_changes"`)) || bytes.Contains(head, []byte(`"msg_type": "object_changes"`))
}
