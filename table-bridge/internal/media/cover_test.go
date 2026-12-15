package media

import (
	"bytes"
	"context"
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
	var packets [][]byte
	if err := encode(context.Background(), track, 1, 0, false, func(p []byte) { packets = append(packets, p) }); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(bytes.Join(packets, nil), []byte("theora")) {
		t.Fatal("обложка попала в поток как видео")
	}
	if got := len(packets); got < 95 || got > 110 {
		t.Fatalf("пакетов %d, нужно около 100", got)
	}
}
