package core

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func near(a, b float64) bool { return math.Abs(a-b) < 1e-6 }

func cutTrack(start float64, end *float64, loop bool) queuedTrack {
	return queuedTrack{id: uuid.New(), name: "Ветер", start: start, end: end, loop: loop}
}

func ptr(v float64) *float64 { return &v }

func TestAudioPlayPauseResume(t *testing.T) {
	t0 := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	st := &audioState{player: audioPlayer{Volume: 1, Via: "web"}}
	if audioPlay(st, t0) {
		t.Fatal("пустая очередь — играть нечего")
	}
	first, second := cutTrack(12, ptr(40), true), cutTrack(0, nil, false)
	st.queue = []queuedTrack{first, second}
	if !audioPlay(st, t0) || *st.player.CurrentEntryID != first.id || !st.player.Playing || st.player.PositionSec != 12 {
		t.Fatalf("play без выбранного трека начинает первый с начала куска: %+v", st.player)
	}
	audioPause(st, t0.Add(3*time.Second))
	if st.player.Playing || !near(float64(st.player.PositionSec), 15) || st.player.PositionAt != nil {
		t.Fatalf("пауза запоминает место: %+v", st.player)
	}
	audioPlay(st, t0.Add(10*time.Second))
	if !st.player.Playing || !near(float64(st.player.PositionSec), 15) || time.Time(*st.player.PositionAt) != t0.Add(10*time.Second) {
		t.Fatalf("play продолжает с места паузы: %+v", st.player)
	}
	kinds := []string{}
	for _, ev := range st.events {
		kinds = append(kinds, ev.kind)
	}
	if strings.Join(kinds, ",") != "play,pause,play" || !near(st.events[1].position, 15) {
		t.Fatalf("журнал: %v %+v", kinds, st.events)
	}
	if audioPlay(st, t0.Add(11*time.Second)); len(st.events) != 3 {
		t.Fatal("play во время игры журнал не пишет")
	}
}

func TestAudioCutPosition(t *testing.T) {
	loop, once := cutTrack(10, ptr(20), true), cutTrack(10, ptr(20), false)
	for _, c := range []struct {
		track queuedTrack
		pos   float64
		want  float64
	}{
		{loop, 5, 10}, {loop, 15, 15}, {loop, 20, 10}, {loop, 35, 15}, {once, 35, 20}, {once, 19.5, 19.5},
		{cutTrack(0, nil, true), 500, 500},
		{queuedTrack{start: 0, loop: true, duration: ptr(60)}, 130, 10},
	} {
		if got := c.track.within(c.pos); !near(got, c.want) {
			t.Errorf("кусок %v..%v по кругу %v, место %v: %v, а надо %v", c.track.start, c.track.end, c.track.loop, c.pos, got, c.want)
		}
	}
	t0 := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	st := &audioState{player: audioPlayer{Volume: 1, Via: "web"}, queue: []queuedTrack{loop}}
	audioPlay(st, t0)
	audioPause(st, t0.Add(25*time.Second))
	if !near(float64(st.player.PositionSec), 15) {
		t.Fatalf("по кругу через 25 с от 10 в куске 10..20 — 15, а не %v", st.player.PositionSec)
	}
}

func TestAudioStopClearAndEntries(t *testing.T) {
	t0 := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	a, b := cutTrack(5, nil, true), cutTrack(0, nil, true)
	st := &audioState{player: audioPlayer{Volume: 1, Via: "web"}, queue: []queuedTrack{a, b}}
	if audioPlayEntry(uuid.New())(st, t0) {
		t.Fatal("чужая запись очереди — отказ")
	}
	audioPlayEntry(b.id)(st, t0)
	audioStop(st, t0.Add(4*time.Second))
	if st.player.Playing || *st.player.CurrentEntryID != b.id || st.player.PositionSec != 0 {
		t.Fatalf("стоп отматывает к началу и оставляет трек: %+v", st.player)
	}
	if ev := st.events[len(st.events)-1]; ev.kind != "stop" || !near(ev.position, 4) {
		t.Fatalf("стоп в журнале с местом: %+v", ev)
	}
	audioStop(st, t0.Add(5*time.Second))
	if len(st.events) != 2 {
		t.Fatal("второй стоп журнал не пишет")
	}
	audioPlay(st, t0.Add(6*time.Second))
	audioClear(st, t0.Add(8*time.Second))
	if !st.clear || st.queue != nil || st.player.CurrentEntryID != nil || st.player.Playing {
		t.Fatalf("очистка: %+v", st.player)
	}
	if ev := st.events[len(st.events)-1]; ev.kind != "stop" || !near(ev.position, 2) {
		t.Fatalf("очистка во время игры — стоп в журнале: %+v", ev)
	}
}

func TestAudioSyncAndVolume(t *testing.T) {
	t0 := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	st := &audioState{player: audioPlayer{Volume: 1, Via: "web"}, queue: []queuedTrack{cutTrack(0, nil, true)}}
	audioPlay(st, t0)
	audioSync(5.4)(st, t0.Add(5*time.Second))
	if len(st.events) != 1 || !near(float64(st.player.PositionSec), 5.4) {
		t.Fatalf("обычная синхронизация журнал не пишет: %+v", st.events)
	}
	audioSync(60)(st, t0.Add(10*time.Second))
	if ev := st.events[len(st.events)-1]; ev.kind != "seek" || ev.position != 60 {
		t.Fatalf("перемотка — в журнал: %+v", st.events)
	}
	audioSync(-3)(st, t0.Add(11*time.Second))
	if st.player.PositionSec != 0 {
		t.Fatal("позиция не меньше нуля")
	}
	audioVolume(7)(st, t0)
	if st.player.Volume != 2 {
		t.Fatal("громкость не больше двух, как у Python")
	}
}

func TestReadPlayer(t *testing.T) {
	id := uuid.New()
	for _, c := range []struct {
		raw string
		ok  bool
	}{
		{`{"current_entry_id":null,"playing":false,"volume":1.0,"position_sec":0.0,"position_at":null,"via":"web"}`, true},
		{`{"current_entry_id":"` + id.String() + `","playing":true,"volume":0.5,"position_sec":12.5,"position_at":"2026-12-23T10:00:00.123456Z","via":"jitsi"}`, true},
		{`{"position_at":"2026-12-23T10:00:00+00:00"}`, true},
		{`{"position_at":"2026-12-23T10:00:00.5"}`, true},
		{`{"via":"radio"}`, false},
		{`{"current_entry_id":"x"}`, false},
		{`{"playing":"yes"}`, false},
		{`{"loud":true}`, false},
		{`[]`, false},
	} {
		if _, ok := readPlayer([]byte(c.raw)); ok != c.ok {
			t.Errorf("%s: %v, а надо %v", c.raw, ok, c.ok)
		}
	}
	p, _ := readPlayer([]byte(`{"current_entry_id":"` + id.String() + `","playing":true,"volume":0.5,"position_sec":12.5,"position_at":"2026-12-23T10:00:00.123456Z","via":"jitsi"}`))
	out, _ := json.Marshal(p)
	want := `{"current_entry_id":"` + id.String() + `","playing":true,"volume":0.5,"position_sec":12.5,"position_at":"2026-12-23T10:00:00.123456Z","via":"jitsi"}`
	if string(out) != want {
		t.Fatalf("плеер пишется как у pydantic:\n%s\n%s", out, want)
	}
}

func TestLibraryEntryShape(t *testing.T) {
	d := 95
	track := audioTrackOut{ID: uuid.New(), Name: "Таверна", URL: "/media/audio/t.mp3", Duration: &d}
	end := pyFloat(30)
	preset := audioPresetOut{ID: uuid.New(), AudioTrackID: track.ID, Name: "Припев", StartSec: 12.5, EndSec: &end,
		Loop: false, Volume: 0.8}
	now := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	e := libraryEntry(track, &preset, now)
	raw, _ := json.Marshal(e)
	var keys []string
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.Token()
	for dec.More() {
		k, _ := dec.Token()
		keys = append(keys, k.(string))
		var skip json.RawMessage
		dec.Decode(&skip)
	}
	if got := strings.Join(keys, ","); got != "id,audio_track_id,track_name,track_url,track_duration,volume,loop,fade_in,fade_out,added_at,preset_id,preset_name,start_sec,end_sec,reason,_position" {
		t.Fatalf("порядок полей AudioQueueEntry: %s", got)
	}
	q := e.queued()
	if q.start != 12.5 || *q.end != 30 || q.loop || *q.presetName != "Припев" || *q.duration != 95 {
		t.Fatalf("заготовка в очереди: %+v", q)
	}
	if plain := libraryEntry(track, nil, now); plain.Volume != 1 || !plain.Loop || plain.PresetID != nil || plain.StartSec != 0 {
		t.Fatalf("трек без заготовки — целиком по кругу на полной громкости: %+v", plain)
	}
}
