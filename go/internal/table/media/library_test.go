package media

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"
)

func TestLibraryDownloadsOnceAndForgetsTheOldest(t *testing.T) {
	asked := map[string]int{}
	l := &Library{Dir: t.TempDir(), Limit: 25, Fetch: func(_ context.Context, path string, into io.Writer) error {
		asked[path]++
		if path == "broken.mp3" {
			_, _ = io.WriteString(into, "half")
			return errors.New("связь оборвалась")
		}
		_, err := io.WriteString(into, strings.Repeat("x", 10))
		return err
	}}
	open := func(path string) string {
		t.Helper()
		file, err := l.Open(context.Background(), path)
		if err != nil {
			t.Fatal(err)
		}
		return file
	}
	a := open("audio/a.mp3")
	open("audio/b.mp3")
	old := time.Now().Add(-time.Hour)
	_ = os.Chtimes(a, old, old)
	if open("audio/a.mp3") != a || asked["audio/a.mp3"] != 1 {
		t.Fatal("трек скачан второй раз")
	}
	_ = os.Chtimes(a, old, old)
	open("audio/../../etc/c.mp3") // путь — только имя для ядра, из папки он не выводит
	if _, err := os.Stat(a); err == nil {
		t.Fatal("старый трек должен уйти, когда папка полна")
	}
	if _, err := l.Open(context.Background(), "broken.mp3"); err == nil {
		t.Fatal("недокачанный трек отдан")
	}
	left, _ := os.ReadDir(l.Dir)
	if len(left) != 2 {
		t.Fatalf("в папке %d файлов, нужно 2", len(left))
	}
}
