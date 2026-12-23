package media

import (
	"context"
	"encoding/binary"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"rpg/internal/table/api"
)

// Пила: значение звука — секунда от начала файла, делённая на десять. По ней видно,
// откуда в файле взят каждый кусок.
func ramp(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("нет ffmpeg")
	}
	track := filepath.Join(t.TempDir(), "ramp.mp3")
	out, err := exec.Command("ffmpeg", "-nostdin", "-loglevel", "error", "-f", "lavfi",
		"-i", "aevalsrc='t/10':s=8000:d=10", track).CombinedOutput()
	if err != nil {
		t.Fatalf("ffmpeg: %v %s", err, out)
	}
	return track
}

func samples(t *testing.T, args ...string) []float32 {
	t.Helper()
	out, err := exec.Command("ffmpeg", append(append([]string{"-nostdin", "-loglevel", "error"}, args...),
		"-f", "f32le", "-ar", "8000", "-ac", "1", "pipe:1")...).Output()
	if err != nil {
		t.Fatalf("ffmpeg: %v", err)
	}
	v := make([]float32, len(out)/4)
	for i := range v {
		v[i] = math.Float32frombits(binary.LittleEndian.Uint32(out[i*4:]))
	}
	return v
}

func TestCutLoopsWithoutAGap(t *testing.T) {
	track := ramp(t)
	end := 4.0
	cut, err := cutFile(context.Background(), track, 2, &end)
	if err != nil {
		t.Fatal(err)
	}
	again, err := cutFile(context.Background(), track, 2, &end)
	if err != nil || again != cut {
		t.Fatalf("готовый кусок берётся из файла: %s %s %v", cut, again, err)
	}
	// Три круга куска 2..4 подряд: везде звук из 2..4, тишины на стыках нет.
	v := samples(t, "-stream_loop", "-1", "-i", cut, "-t", "6")
	if len(v) < 6*8000-100 {
		t.Fatalf("три круга по две секунды, а вышло %d отсчётов", len(v))
	}
	for i := 0; i < len(v); i += 400 {
		if sec := float64(v[i]) * 10; sec < 1.7 || sec > 4.05 {
			t.Fatalf("на %.2f с звук из %.2f с файла, а не из куска 2..4", float64(i)/8000, sec)
		}
	}
	if _, err := os.Stat(cut); err != nil {
		t.Fatal(err)
	}
}

func TestAudioWithinCut(t *testing.T) {
	end := 20.0
	loop := &api.Audio{Path: "a.mp3", Loop: true, StartSec: 10, EndSec: &end}
	once := &api.Audio{Path: "a.mp3", StartSec: 10, EndSec: &end}
	whole := &api.Audio{Path: "a.mp3", Loop: true}
	for _, c := range []struct {
		a         *api.Audio
		pos, want float64
	}{{loop, 3, 10}, {loop, 15, 15}, {loop, 27, 17}, {once, 27, 20}, {whole, 300, 300}} {
		if got := c.a.Within(c.pos); math.Abs(got-c.want) > 1e-9 {
			t.Errorf("%s по кругу %v: место %v → %v, а надо %v", c.a.Source(), c.a.Loop, c.pos, got, c.want)
		}
	}
	if whole.Source() != "a.mp3" || loop.Source() != "a.mp3#10.000-20.000" {
		t.Fatalf("источник: %q %q", whole.Source(), loop.Source())
	}
	// Отрезки для итога: каждый круг куска — свой отрезок с местом в файле.
	t0 := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	state := &api.Audio{Path: "a.mp3", Loop: true, StartSec: 10, EndSec: &end, Playing: true, Position: 10,
		PositionAt: t0.Format(time.RFC3339Nano)}
	var open *OpenCue
	var closed []*ClosedCue
	for s := 0; s <= 25; s++ {
		c, next := Follow(open, state, t0.Add(time.Duration(s)*time.Second))
		open = next
		if c != nil {
			closed = append(closed, c)
		}
	}
	if len(closed) != 2 || closed[0].From != 10 || closed[0].To != 19 || closed[1].From != 10 {
		t.Fatalf("круги куска: %+v", closed)
	}
}
