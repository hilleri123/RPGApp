package media

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"sync"
	"time"
)

// Library keeps the tracks of the session next to the bot: ffmpeg seeks in a file, and the
// same music sounds game after game. Rarely used tracks go away when the folder is full.
type Library struct {
	Dir   string
	Limit int64 // bytes
	// Fetch writes the track from the core into the file.
	Fetch func(ctx context.Context, path string, into io.Writer) error

	mu sync.Mutex
}

var plainExt = regexp.MustCompile(`^\.[a-z0-9]{1,5}$`)

// Open gives a local file of the track and downloads it first if needed.
func (l *Library) Open(ctx context.Context, track string) (string, error) {
	// По одному: два стола с одной песней не должны качать её дважды.
	l.mu.Lock()
	defer l.mu.Unlock()
	sum := sha256.Sum256([]byte(track))
	name := hex.EncodeToString(sum[:16])
	if ext := path.Ext(track); plainExt.MatchString(ext) {
		name += ext
	}
	full := filepath.Join(l.Dir, name)
	if _, err := os.Stat(full); err == nil {
		at := time.Now()
		_ = os.Chtimes(full, at, at)
		return full, nil
	}
	if err := os.MkdirAll(l.Dir, 0o755); err != nil {
		return "", err
	}
	part, err := os.CreateTemp(l.Dir, "*.part")
	if err != nil {
		return "", err
	}
	defer os.Remove(part.Name())
	began := time.Now()
	err = l.Fetch(ctx, track, part)
	if closed := part.Close(); err == nil {
		err = closed
	}
	if err != nil {
		return "", err
	}
	if err := os.Rename(part.Name(), full); err != nil {
		return "", err
	}
	log.Printf("музыка: %s скачан за %s", track, time.Since(began).Round(time.Millisecond))
	l.trim(full)
	return full, nil
}

// trim drops the tracks nobody has played for the longest time.
func (l *Library) trim(keep string) {
	entries, err := os.ReadDir(l.Dir)
	if err != nil {
		return
	}
	var files []os.FileInfo
	var total int64
	for _, entry := range entries {
		if info, err := entry.Info(); err == nil && info.Mode().IsRegular() {
			files = append(files, info)
			total += info.Size()
		}
	}
	sort.Slice(files, func(i, j int) bool { return files[i].ModTime().Before(files[j].ModTime()) })
	for _, info := range files {
		full := filepath.Join(l.Dir, info.Name())
		if total <= l.Limit {
			return
		}
		if full != keep && os.Remove(full) == nil {
			total -= info.Size()
		}
	}
}

// cutFile вырезает кусок трека в свой файл рядом с ним и отдаёт уже готовый.
// Режет фильтром по раскодированному звуку, а не перемоткой: так кусок начинается ровно
// там, где надо, и по кругу замыкается без паузы. FLAC — без потерь, перекодируется потом в Opus.
func cutFile(ctx context.Context, full string, start float64, end *float64) (string, error) {
	trim := "atrim=start=" + strconv.FormatFloat(start, 'f', 3, 64)
	name := strconv.FormatFloat(start, 'f', 3, 64) + "-"
	if end != nil {
		trim += ":end=" + strconv.FormatFloat(*end, 'f', 3, 64)
		name += strconv.FormatFloat(*end, 'f', 3, 64)
	}
	target := full + ".cut-" + name + ".flac"
	if _, err := os.Stat(target); err == nil {
		at := time.Now()
		_ = os.Chtimes(target, at, at)
		return target, nil
	}
	part := target + fmt.Sprintf(".%d.part", time.Now().UnixNano())
	defer os.Remove(part)
	began := time.Now()
	cmd := exec.CommandContext(ctx, "ffmpeg", "-nostdin", "-hide_banner", "-loglevel", "error", "-threads", "1", "-y",
		"-i", full, "-map", "0:a:0", "-af", trim+",asetpts=PTS-STARTPTS", "-c:a", "flac", "-f", "flac", part)
	var complaint bytes.Buffer
	cmd.Stderr = &complaint
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("кусок %s: %w %.300s", target, err, complaint.String())
	}
	if err := os.Rename(part, target); err != nil {
		return "", err
	}
	log.Printf("музыка: кусок %s вырезан за %s", filepath.Base(target), time.Since(began).Round(time.Millisecond))
	return target, nil
}
