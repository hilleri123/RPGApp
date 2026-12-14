package media

import (
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/pion/interceptor"
	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
)

// fakeTrack plays a script: each step moves the clock and delivers one packet.
type fakeTrack struct {
	steps []step
	clock *time.Time
}

type step struct {
	advance time.Duration
	payload int
}

func (f *fakeTrack) SSRC() webrtc.SSRC { return 4242 }

func (f *fakeTrack) ReadRTP() (*rtp.Packet, interceptor.Attributes, error) {
	if len(f.steps) == 0 {
		return nil, nil, io.EOF
	}
	next := f.steps[0]
	f.steps = f.steps[1:]
	*f.clock = f.clock.Add(next.advance)
	payload := make([]byte, next.payload)
	payload[0] = 0x78 // opus TOC byte
	return &rtp.Packet{Header: rtp.Header{Timestamp: uint32(f.clock.UnixMilli() * 48)}, Payload: payload}, nil, nil
}

type chunk struct {
	started, ended time.Time
	size           int64
}

func runRecord(t *testing.T, steps []step) []chunk {
	t.Helper()
	dir := t.TempDir()
	clock := time.Date(2026, 12, 14, 20, 0, 0, 0, time.UTC)
	now = func() time.Time { return clock }
	t.Cleanup(func() { now = time.Now })
	book := NewBook()
	book.owners[4242] = "room@conference/alice"
	var got []chunk
	newFile := func() (string, error) {
		file, err := os.CreateTemp(dir, "rec-*.ogg.part")
		if err != nil {
			return "", err
		}
		return file.Name(), file.Close()
	}
	record(&fakeTrack{steps: steps, clock: &clock}, book, newFile, func(id, name string, started, ended time.Time, path string) {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("chunk file missing: %v", err)
		}
		if id != "room@conference/alice" || name != "alice" {
			t.Fatalf("speaker %q %q", id, name)
		}
		got = append(got, chunk{started, ended, info.Size()})
		os.Remove(path)
	}, nil)
	left, _ := filepath.Glob(filepath.Join(dir, "*"))
	if len(left) != 0 {
		t.Fatalf("files left behind: %v", left)
	}
	return got
}

func speech(n int) []step {
	steps := make([]step, n)
	for i := range steps {
		steps[i] = step{advance: 20 * time.Millisecond, payload: 80}
	}
	return steps
}

func TestRecordCutsLongSpeechIntoChunks(t *testing.T) {
	// 7 minutes of speech → 3 + 3 + 1 minutes.
	chunks := runRecord(t, speech(7*60*50))
	if len(chunks) != 3 {
		t.Fatalf("want 3 chunks, got %d", len(chunks))
	}
	for i, c := range chunks[:2] {
		if d := c.ended.Sub(c.started); d < ChunkLength-time.Second || d > ChunkLength {
			t.Fatalf("chunk %d lasts %v", i, d)
		}
	}
	if !chunks[1].started.After(chunks[0].ended) && !chunks[1].started.Equal(chunks[0].ended.Add(20*time.Millisecond)) {
		t.Fatalf("chunks overlap: %v then %v", chunks[0].ended, chunks[1].started)
	}
}

func TestRecordDropsSilence(t *testing.T) {
	steps := make([]step, 3000)
	for i := range steps {
		steps[i] = step{advance: 20 * time.Millisecond, payload: 3}
	}
	if chunks := runRecord(t, steps); len(chunks) != 0 {
		t.Fatalf("silence must not be sent, got %d chunks", len(chunks))
	}
}

func TestRecordStartsNewChunkAfterPause(t *testing.T) {
	steps := append(speech(200), step{advance: 30 * time.Second, payload: 80})
	steps = append(steps, speech(200)...)
	chunks := runRecord(t, steps)
	if len(chunks) != 2 {
		t.Fatalf("want 2 chunks around the pause, got %d", len(chunks))
	}
	if gap := chunks[1].started.Sub(chunks[0].ended); gap < 29*time.Second {
		t.Fatalf("second chunk must start after the pause, gap %v", gap)
	}
}

func TestRecordSkipsBotOwnSound(t *testing.T) {
	dir := t.TempDir()
	book := NewBook()
	book.SetSelf(4242)
	calls := 0
	clock := time.Now()
	record(&fakeTrack{steps: speech(500), clock: &clock}, book, func() (string, error) {
		file, err := os.CreateTemp(dir, "x-*")
		if err != nil {
			return "", err
		}
		return file.Name(), file.Close()
	}, func(string, string, time.Time, time.Time, string) { calls++ }, nil)
	if calls != 0 {
		t.Fatalf("own sound must not be recorded")
	}
}
