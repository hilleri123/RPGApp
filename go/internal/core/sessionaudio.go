package core

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Музыка стола: очередь треков (строки session_audio_queue) и плеер (.audio_player в документе
// Redis). Отметки «сыграно» у трека нет: что, когда и с какого места играло, ложится строкой
// журнала стола (log_type "audio"). Её видит только мастер, по ней ход музыки можно восстановить.
//
// У трека в очереди бывает заготовка: кусок файла от start_sec до end_sec, по кругу или один раз.
// Позиция плеера — место в файле, не в куске.

type audioPlayer struct {
	CurrentEntryID *uuid.UUID `json:"current_entry_id"`
	Playing        bool       `json:"playing"`
	Volume         pyFloat    `json:"volume"`
	PositionSec    pyFloat    `json:"position_sec"`
	PositionAt     *pyTime    `json:"position_at"`
	Via            string     `json:"via"`
}

// queuedTrack — то из записи очереди, что нужно плееру и журналу.
type queuedTrack struct {
	id         uuid.UUID
	track      *uuid.UUID
	name       string
	preset     *uuid.UUID
	presetName *string
	start      float64
	end        *float64
	loop       bool
	duration   *float64
}

// audioEvent — строка журнала: play, pause, stop, seek.
type audioEvent struct {
	kind     string
	entry    queuedTrack
	position float64
}

type audioState struct {
	player audioPlayer
	queue  []queuedTrack
	added  *queueEntry // новая запись очереди (трек из библиотеки)
	clear  bool        // очередь очищена
	events []audioEvent
}

func (st *audioState) find(id *uuid.UUID) *queuedTrack {
	if id == nil {
		return nil
	}
	for i := range st.queue {
		if st.queue[i].id == *id {
			return &st.queue[i]
		}
	}
	return nil
}

// position — где играет сейчас: с учётом прошедшего времени и куска заготовки.
func (st *audioState) position(now time.Time) float64 {
	p := st.player
	pos := float64(p.PositionSec)
	if p.Playing && p.PositionAt != nil {
		pos += now.Sub(time.Time(*p.PositionAt)).Seconds()
	}
	if entry := st.find(p.CurrentEntryID); entry != nil {
		return entry.within(pos)
	}
	return math.Max(0, pos)
}

// within переводит место в файле в место внутри куска: по кругу — с начала куска, иначе — его конец.
func (t queuedTrack) within(pos float64) float64 {
	pos = math.Max(pos, t.start)
	end := t.end
	if end == nil {
		end = t.duration
	}
	if end == nil || *end <= t.start || pos < *end {
		return pos
	}
	if !t.loop {
		return *end
	}
	return t.start + math.Mod(pos-t.start, *end-t.start)
}

func (st *audioState) start(entry queuedTrack, now time.Time) {
	at := pyTime(now)
	id := entry.id
	st.player.CurrentEntryID = &id
	st.player.Playing = true
	st.player.PositionSec = pyFloat(entry.start)
	st.player.PositionAt = &at
	st.events = append(st.events, audioEvent{kind: "play", entry: entry, position: entry.start})
}

// audioCommand — одна команда мастера. false — отказ без изменений.
type audioCommand func(st *audioState, now time.Time) bool

func audioPlay(st *audioState, now time.Time) bool {
	entry := st.find(st.player.CurrentEntryID)
	if entry == nil {
		if len(st.queue) == 0 {
			return false
		}
		st.start(st.queue[0], now)
		return true
	}
	if st.player.Playing {
		return true
	}
	pos := entry.within(float64(st.player.PositionSec))
	at := pyTime(now)
	st.player.Playing, st.player.PositionSec, st.player.PositionAt = true, pyFloat(pos), &at
	st.events = append(st.events, audioEvent{kind: "play", entry: *entry, position: pos})
	return true
}

func audioPause(st *audioState, now time.Time) bool {
	if !st.player.Playing {
		return true
	}
	pos := st.position(now)
	st.player.Playing, st.player.PositionSec, st.player.PositionAt = false, pyFloat(pos), nil
	if entry := st.find(st.player.CurrentEntryID); entry != nil {
		st.events = append(st.events, audioEvent{kind: "pause", entry: *entry, position: pos})
	}
	return true
}

// audioStop останавливает и отматывает к началу куска; трек остаётся выбранным.
func audioStop(st *audioState, now time.Time) bool {
	entry := st.find(st.player.CurrentEntryID)
	if entry != nil && st.player.Playing {
		st.events = append(st.events, audioEvent{kind: "stop", entry: *entry, position: st.position(now)})
	}
	start := 0.0
	if entry != nil {
		start = entry.start
	}
	st.player.Playing, st.player.PositionSec, st.player.PositionAt = false, pyFloat(start), nil
	return true
}

func audioClear(st *audioState, now time.Time) bool {
	if entry := st.find(st.player.CurrentEntryID); entry != nil && st.player.Playing {
		st.events = append(st.events, audioEvent{kind: "stop", entry: *entry, position: st.position(now)})
	}
	st.player.CurrentEntryID, st.player.Playing, st.player.PositionSec, st.player.PositionAt = nil, false, 0, nil
	st.queue, st.clear = nil, true
	return true
}

func audioPlayEntry(id uuid.UUID) audioCommand {
	return func(st *audioState, now time.Time) bool {
		entry := st.find(&id)
		if entry == nil {
			return false
		}
		st.start(*entry, now)
		return true
	}
}

func audioVolume(v float64) audioCommand {
	return func(st *audioState, _ time.Time) bool {
		st.player.Volume = pyFloat(math.Max(0, math.Min(2, v)))
		return true
	}
}

// seekSlack — синхронизация мастера раз в пять секунд уходит от расчётной позиции на доли
// секунды; дальше этого — мастер передвинул бегунок, это пишется в журнал.
const seekSlack = 2.0

func audioSync(v float64) audioCommand {
	return func(st *audioState, now time.Time) bool {
		pos := math.Max(0, v)
		if entry := st.find(st.player.CurrentEntryID); entry != nil && st.player.Playing &&
			math.Abs(st.position(now)-pos) > seekSlack {
			st.events = append(st.events, audioEvent{kind: "seek", entry: *entry, position: pos})
		}
		at := pyTime(now)
		st.player.PositionSec, st.player.PositionAt = pyFloat(pos), &at
		return true
	}
}

// queueEntry — AudioQueueEntry, поля в порядке модели.
type queueEntry struct {
	ID            uuid.UUID   `json:"id"`
	AudioTrackID  uuid.UUID   `json:"audio_track_id"`
	TrackName     string      `json:"track_name"`
	TrackURL      string      `json:"track_url"`
	TrackDuration *pyFloat    `json:"track_duration"`
	Volume        pyFloat     `json:"volume"`
	Loop          bool        `json:"loop"`
	FadeIn        pyFloat     `json:"fade_in"`
	FadeOut       pyFloat     `json:"fade_out"`
	AddedAt       pyTime      `json:"added_at"`
	PresetID      *uuid.UUID  `json:"preset_id"`
	PresetName    *string     `json:"preset_name"`
	StartSec      pyFloat     `json:"start_sec"`
	EndSec        *pyFloat    `json:"end_sec"`
	Reason        queueReason `json:"reason"`
	Position      int         `json:"_position"`
}

type queueReason struct {
	Type         string     `json:"type"`
	ExposureID   uuid.UUID  `json:"exposure_id"`
	ExposureName string     `json:"exposure_name"`
	SourceType   string     `json:"source_type"`
	SourceName   string     `json:"source_name"`
	SourceID     uuid.UUID  `json:"source_id"`
	SceneName    *string    `json:"scene_name"`
	SceneID      *uuid.UUID `json:"scene_id"`
}

// libraryEntry — трек из библиотеки (enqueue_track), с заготовкой или целиком на полной громкости.
func libraryEntry(t audioTrackOut, p *audioPresetOut, now time.Time) queueEntry {
	e := queueEntry{ID: uuid.New(), AudioTrackID: t.ID, TrackName: t.Name, TrackURL: t.URL, Volume: 1, Loop: true,
		AddedAt: pyTime(now), Reason: queueReason{Type: "exposure_applied", ExposureID: uuid.New(),
			ExposureName: "Библиотека", SourceType: "location", SourceName: t.Name, SourceID: t.ID}}
	if t.Duration != nil {
		d := pyFloat(*t.Duration)
		e.TrackDuration = &d
	}
	if p != nil {
		id, name := p.ID, p.Name
		e.PresetID, e.PresetName, e.StartSec, e.EndSec = &id, &name, p.StartSec, p.EndSec
		e.Volume, e.Loop, e.FadeIn, e.FadeOut = p.Volume, p.Loop, p.FadeIn, p.FadeOut
	}
	return e
}

func (e queueEntry) queued() queuedTrack {
	q := queuedTrack{id: e.ID, track: &e.AudioTrackID, name: e.TrackName, preset: e.PresetID, presetName: e.PresetName,
		start: float64(e.StartSec), loop: e.Loop}
	if e.EndSec != nil {
		v := float64(*e.EndSec)
		q.end = &v
	}
	if e.TrackDuration != nil {
		v := float64(*e.TrackDuration)
		q.duration = &v
	}
	return q
}

func audioEnqueue(entry queueEntry, play bool) audioCommand {
	return func(st *audioState, now time.Time) bool {
		entry.Position = len(st.queue)
		st.added = &entry
		st.queue = append(st.queue, entry.queued())
		if play {
			st.start(entry.queued(), now)
		}
		return true
	}
}

func numOf(v any) (float64, bool) {
	switch x := v.(type) {
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	case float64:
		return x, true
	}
	return 0, false
}

// readQueued разбирает запись очереди; false — запись не той формы, музыку ведёт Python.
func readQueued(body map[string]any) (queuedTrack, bool) {
	id := uidOf(body["id"])
	name, okName := body["track_name"].(string)
	if id == nil || !okName {
		return queuedTrack{}, false
	}
	q := queuedTrack{id: *id, track: uidOf(body["audio_track_id"]), name: name, preset: uidOf(body["preset_id"]), loop: true}
	if n, ok := body["preset_name"].(string); ok {
		q.presetName = &n
	}
	if l, ok := body["loop"].(bool); ok {
		q.loop = l
	}
	if v, ok := numOf(body["start_sec"]); ok {
		q.start = v
	}
	if v, ok := numOf(body["end_sec"]); ok {
		q.end = &v
	}
	if v, ok := numOf(body["track_duration"]); ok {
		q.duration = &v
	}
	return q, true
}

// readPlayer — AudioPlayerState из документа. false — не той формы, ведёт Python.
func readPlayer(raw []byte) (audioPlayer, bool) {
	p := audioPlayer{Volume: 1, Via: "web"}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || fields == nil {
		return p, false
	}
	for key, v := range fields {
		var ok bool
		switch key {
		case "current_entry_id":
			if isNull(v) {
				ok = true
				break
			}
			var s string
			if json.Unmarshal(v, &s) == nil {
				if id, err := uuid.Parse(s); err == nil {
					p.CurrentEntryID, ok = &id, true
				}
			}
		case "playing":
			ok = json.Unmarshal(v, &p.Playing) == nil
		case "volume", "position_sec":
			var f float64
			if ok = json.Unmarshal(v, &f) == nil; ok {
				if key == "volume" {
					p.Volume = pyFloat(f)
				} else {
					p.PositionSec = pyFloat(f)
				}
			}
		case "position_at":
			if isNull(v) {
				ok = true
				break
			}
			var s string
			if json.Unmarshal(v, &s) == nil {
				if at, err := parseMark(s); err == nil {
					t := pyTime(at)
					p.PositionAt, ok = &t, true
				}
			}
		case "via":
			ok = json.Unmarshal(v, &p.Via) == nil && (p.Via == "web" || p.Via == "jitsi")
		}
		if !ok {
			return p, false
		}
	}
	return p, true
}

// parseMark — время, как его пишет pydantic: с поясом или без (тогда UTC).
func parseMark(value string) (time.Time, error) {
	if mark, err := time.Parse(time.RFC3339Nano, value); err == nil {
		return mark, nil
	}
	mark, err := time.Parse("2006-01-02T15:04:05.999999", value)
	if err != nil {
		return time.Time{}, err
	}
	return mark.UTC(), nil
}

func (s *Server) audioPlayerOf(ctx context.Context, w *liveWorld) (audioPlayer, bool) {
	raw, err := s.Redis.Do(ctx, "JSON.GET", sessionKey(w.session, w.launched), ".audio_player").Text()
	if err != nil {
		return audioPlayer{}, false
	}
	return readPlayer([]byte(raw))
}

// audioReady — плеер и очередь той формы, которую Go понимает.
func audioReady(ctx context.Context, s *Server, w *liveWorld) bool {
	if _, ok := s.audioPlayerOf(ctx, w); !ok {
		return false
	}
	for _, body := range w.audio {
		if _, ok := readQueued(body); !ok {
			return false
		}
	}
	return true
}

func parseAudioAction(b *Body) (wsAction, bool) {
	role, kind, ok := actionBase(b)
	if !ok || role != "master" {
		return wsAction{}, false
	}
	var cmd audioCommand
	var enqueue *struct {
		track  uuid.UUID
		preset *uuid.UUID
		play   bool
	}
	switch kind {
	case "audio_command":
		name, ok := reqStr(b, "command")
		if !ok {
			return wsAction{}, false
		}
		cmd = map[string]audioCommand{"play": audioPlay, "pause": audioPause, "stop": audioStop, "clear_queue": audioClear}[name]
	case "audio_command_play_entry":
		raw, ok := reqStr(b, "entry_id")
		if !ok {
			return wsAction{}, false
		}
		id, err := uuid.Parse(raw)
		if err != nil {
			cmd = func(*audioState, time.Time) bool { return false } // такой записи в очереди нет
		} else {
			cmd = audioPlayEntry(id)
		}
	case "audio_command_set_volume", "audio_command_sync_position":
		name := map[string]string{"audio_command_set_volume": "volume", "audio_command_sync_position": "position_sec"}[kind]
		if !b.Has(name) {
			return wsAction{}, false
		}
		v := b.FloatOrNil(name)
		if v == nil || math.IsNaN(*v) || math.IsInf(*v, 0) {
			return wsAction{}, false
		}
		if kind == "audio_command_set_volume" {
			cmd = audioVolume(*v)
		} else {
			cmd = audioSync(*v)
		}
	case "audio_command_enqueue_track":
		track, ok := reqUUID(b, "audio_track_id")
		if !ok {
			return wsAction{}, false
		}
		enqueue = &struct {
			track  uuid.UUID
			preset *uuid.UUID
			play   bool
		}{track: track, play: true}
		if b.Has("play") {
			v := b.strictBool("play")
			if v == nil {
				return wsAction{}, false
			}
			enqueue.play = *v
		}
		if b.Raw("preset_id") != nil {
			id, ok := reqUUID(b, "preset_id")
			if !ok {
				return wsAction{}, false
			}
			enqueue.preset = &id
		}
	default:
		return wsAction{}, false
	}
	if b.Err() != nil || cmd == nil && enqueue == nil {
		return wsAction{}, false
	}
	extra := &[]string{}
	return wsAction{role: "master", kind: kind, fields: []string{"audio_player", "audio_queue"}, extra: extra,
		logs: true, runtime: true, ready: audioReady,
		run: func(ctx context.Context, s *Server, w *liveWorld, u User) (bool, error) {
			now := time.Now()
			if enqueue != nil {
				t, err := s.track(ctx, enqueue.track)
				if errors.Is(err, trackNotFound) {
					return false, nil
				}
				if err != nil {
					return false, err
				}
				var preset *audioPresetOut
				if enqueue.preset != nil {
					p, err := s.preset(ctx, s.DB, *enqueue.preset)
					if errors.Is(err, presetNotFound) || err == nil && p.AudioTrackID != t.ID {
						return false, nil
					}
					if err != nil {
						return false, err
					}
					preset = &p
				}
				cmd = audioEnqueue(libraryEntry(t, preset, now), enqueue.play)
			}
			player, ok := s.audioPlayerOf(ctx, w)
			if !ok {
				return false, nil
			}
			st := &audioState{player: player}
			for _, body := range w.audio {
				q, ok := readQueued(body)
				if !ok {
					return false, nil
				}
				st.queue = append(st.queue, q)
			}
			if !cmd(st, now) {
				return false, nil
			}
			if err := s.saveAudio(ctx, w, st); err != nil {
				return false, err
			}
			if len(st.events) > 0 {
				if err := s.addAudioLog(ctx, w, u.ID, st.events, now); err != nil {
					return false, err
				}
				*extra = append(*extra, "logs")
			}
			return true, nil
		}}, true
}

// saveAudio пишет очередь в базу и плеер в документ.
func (s *Server) saveAudio(ctx context.Context, w *liveWorld, st *audioState) error {
	if st.added != nil || st.clear {
		_, err := inTx(ctx, s, func(tx pgx.Tx) (bool, error) {
			if st.clear {
				// Как SessionObjectStore.save: ушедшие записи — строкой «gone» в журнал.
				if _, err := tx.Exec(ctx, `INSERT INTO object_change (object_type, object_id, version, op, session_id, changed_at)
					SELECT 'audio_queue', id, greatest(version, 1), 'gone', session_id, now() FROM session_audio_queue
					WHERE session_id = $1`, w.session); err != nil {
					return false, err
				}
				if _, err := tx.Exec(ctx, `DELETE FROM session_audio_queue WHERE session_id = $1`, w.session); err != nil {
					return false, err
				}
			}
			if e := st.added; e != nil {
				text, err := json.Marshal(e)
				if err != nil {
					return false, err
				}
				if _, err := tx.Exec(ctx, `INSERT INTO session_audio_queue (id, session_id, position, body)
					VALUES ($1, $2, $3, $4::text::json)`, e.ID, w.session, e.Position, string(text)); err != nil {
					return false, err
				}
			}
			return true, nil
		})
		if err != nil {
			return err
		}
	}
	text, err := json.Marshal(st.player)
	if err != nil {
		return err
	}
	key := sessionKey(w.session, w.launched)
	if err := s.Redis.Do(ctx, "JSON.SET", key, ".audio_player", string(text)).Err(); err != nil {
		return err
	}
	if st.added != nil || st.clear {
		// set_field("audio_queue"): очередью владеет база, в документе она пуста.
		_ = s.Redis.Do(ctx, "JSON.SET", key, ".audio_queue", "[]").Err()
	}
	return nil
}

// addAudioLog пишет события музыки строками журнала стола.
func (s *Server) addAudioLog(ctx context.Context, w *liveWorld, user uuid.UUID, events []audioEvent, now time.Time) error {
	raw := func(v any) json.RawMessage { out, _ := json.Marshal(v); return out }
	lines := make([]ordered, 0, len(events))
	for _, ev := range events {
		e := ev.entry
		lines = append(lines, ordered{}.with("id", raw(uuid.New())).with("dt", raw(pyTime(now))).with("user_id", raw(user)).
			with("log_type", raw("audio")).with("event", raw(ev.kind)).with("entry_id", raw(e.id)).
			with("audio_track_id", raw(e.track)).with("track_name", raw(e.name)).with("preset_id", raw(e.preset)).
			with("preset_name", raw(e.presetName)).with("position_sec", raw(pyFloat(math.Round(ev.position*1000)/1000))))
	}
	return s.insertLogLines(ctx, w, lines)
}

// insertLogLines дописывает строки в конец журнала стола (session_log_line, _position — по порядку).
// Строка с id, который в журнале этой игры уже есть (правила прислали ту же строку на следующем шаге),
// обновляется на месте со строкой «updated» в журнал, как SessionObjectStore.save у Python: голая
// вставка роняла весь журнал шага.
func (s *Server) insertLogLines(ctx context.Context, w *liveWorld, lines []ordered) error {
	_, err := inTx(ctx, s, func(tx pgx.Tx) (bool, error) {
		var count int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM session_log_line WHERE session_id = $1`, w.session).Scan(&count); err != nil {
			return false, err
		}
		for _, line := range lines {
			var id uuid.UUID
			if err := json.Unmarshal(line.get("id"), &id); err != nil {
				return false, err
			}
			var kept json.RawMessage
			err := tx.QueryRow(ctx, `SELECT coalesce(body::jsonb -> '_position', 'null') FROM session_log_line
				WHERE id = $1 AND session_id = $2`, id, w.session).Scan(&kept)
			if err == nil {
				text, err := line.with("_position", kept).MarshalJSON()
				if err != nil {
					return false, err
				}
				tag, err := tx.Exec(ctx, `UPDATE session_log_line SET body = $3::text::json
					WHERE id = $1 AND session_id = $2 AND body::jsonb IS DISTINCT FROM $3::text::jsonb`, id, w.session, string(text))
				if err != nil {
					return false, err
				}
				if tag.RowsAffected() > 0 {
					if _, err := tx.Exec(ctx, `INSERT INTO object_change (object_type, object_id, version, op, session_id, changed_at)
						VALUES ('log', $1, 1, 'updated', $2, now())`, id, w.session); err != nil {
						return false, err
					}
				}
				continue
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				return false, err
			}
			pos, _ := json.Marshal(count)
			count++
			text, err := line.with("_position", pos).MarshalJSON()
			if err != nil {
				return false, err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO session_log_line (id, session_id, body) VALUES ($1, $2, $3::text::json)`,
				id, w.session, string(text)); err != nil {
				return false, err
			}
		}
		return true, nil
	})
	if err != nil {
		return err
	}
	// set_field("logs"): журнал документа Redis пуст, им владеет база.
	_ = s.Redis.Do(ctx, "JSON.SET", sessionKey(w.session, w.launched), ".logs", "[]").Err()
	return nil
}
