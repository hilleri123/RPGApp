package media

import (
	"bytes"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestACoverInsideATrackIsNotEncoded(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("нет ffmpeg")
	}
	track := filepath.Join(t.TempDir(), "cover.mp3")
	out, err := exec.Command("ffmpeg", "-nostdin", "-loglevel", "error",
		"-f", "lavfi", "-i", "sine=duration=2", "-f", "lavfi", "-i", "color=red:s=64x64:d=1",
		"-map", "0", "-map", "1", "-frames:v", "1", "-c:v", "mjpeg", "-disposition:v", "attached_pic", track).CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	opus, err := toOpus(track, 1)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(opus, []byte("theora")) {
		t.Fatal("обложка попала в поток как видео")
	}
	if got := len(opusPackets(opus)); got < 95 || got > 110 {
		t.Fatalf("пакетов %d, нужно около 100", got)
	}
}
