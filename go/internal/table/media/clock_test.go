package media

import (
	"context"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/webrtc/v4/pkg/media"

	"rpg/internal/table/api"
)

type tapeRecorder struct {
	mu   sync.Mutex
	sent []int
}

func (r *tapeRecorder) WriteSample(s media.Sample) error {
	r.mu.Lock()
	r.sent = append(r.sent, len(s.Data))
	r.mu.Unlock()
	return nil
}

func (r *tapeRecorder) lengths() []int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]int(nil), r.sent...)
}

var root string

func fromRoot(_ context.Context, path string) (string, error) { return filepath.Join(root, path), nil }

// noise makes a track that is never silent.
func noise(t *testing.T, seconds string) {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("нет ffmpeg")
	}
	root = t.TempDir()
	out, err := exec.Command("ffmpeg", "-nostdin", "-loglevel", "error", "-f", "lavfi",
		"-i", "anoisesrc=amplitude=0.3:duration="+seconds, filepath.Join(root, "a.mp3")).CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
}

func start(t *testing.T, state api.Audio) (*tapeRecorder, *atomic.Pointer[api.Audio]) {
	t.Helper()
	settle := VolumeSettle
	VolumeSettle = 100 * time.Millisecond
	var audio atomic.Pointer[api.Audio]
	audio.Store(&state)
	ctx, cancel := context.WithCancel(context.Background())
	track := &tapeRecorder{}
	over := make(chan struct{})
	go func() { play(ctx, track, &audio, fromRoot); close(over) }()
	t.Cleanup(func() { cancel(); <-over; VolumeSettle = settle })
	return track, &audio
}

func since(d time.Duration) string {
	return time.Now().Add(-d).UTC().Format(time.RFC3339Nano)
}

// unbroken checks that music began soon and never stopped.
func unbroken(t *testing.T, sent []int) {
	t.Helper()
	first := -1
	for i, n := range sent {
		if n > len(silence) && first < 0 {
			first = i
		}
		if first >= 0 && n <= len(silence) {
			t.Fatalf("пакет %d: музыка прервалась", i)
		}
	}
	if first < 0 || first > 60 {
		t.Fatalf("музыка началась с пакета %d, нужно раньше", first)
	}
}

func TestMusicGoesOnWhileTheVolumeChanges(t *testing.T) {
	noise(t, "60")
	state := api.Audio{Path: "a.mp3", Volume: 1, Playing: true, PositionAt: since(0)}
	track, audio := start(t, state)
	time.Sleep(1500 * time.Millisecond)
	state.Volume = 0.2
	audio.Store(&state)
	time.Sleep(3500 * time.Millisecond)
	sent := track.lengths()
	if len(sent) < 240 || len(sent) > 255 {
		t.Fatalf("за 5 секунд ушло %d пакетов, нужно около 250", len(sent))
	}
	unbroken(t, sent)
}

func TestALoopedTrackGoesOnPastItsEnd(t *testing.T) {
	noise(t, "3")
	// Бот вошёл, когда трек крутится уже давно, и до конца круга ещё секунда.
	track, _ := start(t, api.Audio{Path: "a.mp3", Volume: 1, Playing: true, Loop: true, PositionAt: since(62 * time.Second)})
	time.Sleep(6 * time.Second)
	unbroken(t, track.lengths())
}

func TestATrackEndsWithSilence(t *testing.T) {
	noise(t, "2")
	track, _ := start(t, api.Audio{Path: "a.mp3", Volume: 1, Playing: true, PositionAt: since(0)})
	time.Sleep(3500 * time.Millisecond)
	sent := track.lengths()
	for i, n := range sent[len(sent)-40:] {
		if n > len(silence) {
			t.Fatalf("пакет %d с конца: после трека должна быть тишина", 40-i)
		}
	}
}

func TestPauseAndSeek(t *testing.T) {
	noise(t, "60")
	state := api.Audio{Path: "a.mp3", Volume: 1, Playing: true, PositionAt: since(0)}
	track, audio := start(t, state)
	time.Sleep(time.Second)
	paused := state
	paused.Playing, paused.Position, paused.PositionAt = false, 1, ""
	audio.Store(&paused)
	time.Sleep(500 * time.Millisecond)
	quiet := track.lengths()
	for _, n := range quiet[len(quiet)-15:] {
		if n > len(silence) {
			t.Fatal("на паузе должна быть тишина")
		}
	}
	for _, place := range []float64{1, 40, 5} {
		seek := state
		seek.Position, seek.PositionAt = place, since(0)
		audio.Store(&seek)
		before := len(track.lengths())
		time.Sleep(1500 * time.Millisecond)
		unbroken(t, track.lengths()[before+2:])
	}
}
