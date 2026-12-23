package media

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"log"
	"os/exec"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"

	"rpg/internal/table/api"
)

// frame is the length of one Opus packet; ffmpeg is told to make them all this long.
const frame = 20 * time.Millisecond

// VolumeSettle is how long the volume must stay put before the track is re-encoded.
var VolumeSettle = 1500 * time.Millisecond

// Playback goes packet after packet. It jumps only when it is this far from the shared
// clock, that is after a seek: following the clock exactly drops packets, and it crackles.
const seekSlack = 50

// How many packets are prepared ahead: five seconds. ffmpeg waits when there are enough,
// so a track costs little CPU and memory however long it is.
const ahead = 250

// A track with a new volume is prepared from this far ahead and takes over right there.
const lead = 50

// The first packets after a start from the middle are broken: the decoder and the encoder
// need a moment to settle. So many are prepared earlier and thrown away.
const warmUp = 10

// How many times faster than real time a track is encoded while the five seconds fill up.
// At full speed ffmpeg eats the bot's CPU limit, and the sending itself stutters.
const fillRate = "8"

// reel is a track being encoded from some place on. Packets are numbered by the shared
// clock; a looped track just goes on, its numbers do not start over.
type reel struct {
	key, path string // path — Audio.Source: файл и кусок в нём
	next      int    // number of the packet that comes out next
	packets   chan []byte
	stop      context.CancelFunc
}

func load(ctx context.Context, open OpenFunc, state *api.Audio, from int) *reel {
	ctx, cancel := context.WithCancel(ctx)
	r := &reel{key: trackKey(state), path: state.Source(), next: from, packets: make(chan []byte, ahead), stop: cancel}
	go func() {
		defer cancel()
		defer close(r.packets)
		file, err := open(ctx, state.Path)
		if err == nil && state.Cut() {
			// Кусок заготовки вырезан в свой файл: так он и по кругу идёт без шва.
			file, err = cutFile(ctx, file, state.StartSec, state.EndSec)
		}
		if err == nil {
			log.Printf("музыка: %s с %s", state.Source(), time.Duration(from)*frame)
			spare := min(warmUp, from)
			err = encode(ctx, file, state.Volume, time.Duration(from-spare)*frame, state.Loop, func(packet []byte) {
				if spare > 0 {
					spare--
					return
				}
				select {
				case r.packets <- packet:
				case <-ctx.Done():
				}
			})
		}
		if err != nil && ctx.Err() == nil {
			log.Printf("музыка: %v", err)
		}
	}()
	return r
}

// skipTo throws away packets before the given place.
func (r *reel) skipTo(want int) {
	for r.next < want {
		if r.take() == nil {
			return
		}
	}
}

// take gives the next packet, or nil when it is not ready or the track is over.
func (r *reel) take() []byte {
	select {
	case packet, ok := <-r.packets:
		if ok {
			r.next++
		}
		return packet
	default:
		return nil
	}
}

type sampleWriter interface {
	WriteSample(media.Sample) error
}

var _ sampleWriter = (*webrtc.TrackLocalStaticSample)(nil)

func play(ctx context.Context, track sampleWriter, audio *atomic.Pointer[api.Audio], open OpenFunc) {
	var current, coming *reel
	drop := func(r **reel) {
		if *r != nil {
			(*r).stop()
			*r = nil
		}
	}
	starting := false
	pending := ""
	var pendingSince time.Time
	due := time.Now()
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		state := audio.Load()
		var packet []byte
		if state == nil || state.Path == "" {
			drop(&current)
			drop(&coming)
			pending = ""
		} else if state.Playing {
			key := trackKey(state)
			// Пакеты считаются от начала того, что играет: файла или куска заготовки.
			want := int(max(heardPosition(state)-time.Duration(state.StartSec*float64(time.Second)), 0) / frame)
			if key != pending {
				pending = key
				pendingSince = time.Now()
			}
			switch {
			case current == nil || current.path != state.Source() || far(current.next, want) && !starting:
				// A new track or a seek: start from here at once.
				drop(&coming)
				drop(&current)
				current = load(ctx, open, state, want)
				starting = true
			case current.key != key && (coming == nil || coming.key != key) && time.Since(pendingSince) >= VolumeSettle:
				// A new volume: the old sound goes on until the new one is ready.
				drop(&coming)
				coming = load(ctx, open, state, current.next+lead)
			}
			if coming != nil && current.next >= coming.next {
				coming.skipTo(current.next)
				if len(coming.packets) > 0 && coming.next == current.next {
					drop(&current)
					current, coming = coming, nil
				}
			}
			if starting {
				// ffmpeg takes a moment; what the room has missed meanwhile is skipped.
				current.skipTo(want)
			}
			packet = current.take()
			if packet != nil {
				starting = false
			}
		}
		if packet == nil {
			packet = silence
		}
		_ = track.WriteSample(media.Sample{Data: packet, Duration: frame})
		due = due.Add(frame)
		wait := time.Until(due)
		if wait < -10*frame {
			// The process was frozen for a while: start counting anew, not in a burst.
			due = time.Now()
			wait = 0
		}
		timer.Reset(max(wait, 0))
	}
}

func far(next, want int) bool {
	return next-want > seekSlack || want-next > seekSlack
}

func trackKey(state *api.Audio) string {
	return state.Source() + "|" + formatVolume(state.Volume) + "|" + strconv.FormatBool(state.Loop)
}

// encode turns a track into Opus from the given place on and hands over packets as they come.
// A looped track never ends by itself.
func encode(ctx context.Context, path string, volume float64, from time.Duration, loop bool, add func([]byte)) error {
	if volume <= 0 {
		volume = 1
	}
	args := []string{"-nostdin", "-hide_banner", "-loglevel", "error", "-threads", "1", "-readrate", fillRate}
	if loop {
		args = append(args, "-stream_loop", "-1")
		if from > 0 {
			if total := trackLength(ctx, path); total > 0 {
				from %= total
			}
		}
	}
	if from > 0 {
		args = append(args, "-ss", strconv.FormatFloat(from.Seconds(), 'f', 3, 64))
	}
	// Только звук: обложку альбома ffmpeg иначе кодирует как видео и съедает больше гигабайта.
	args = append(args, "-i", path, "-map", "0:a:0",
		"-filter:a", "volume="+formatVolume(volume),
		"-c:a", "libopus", "-ar", "48000", "-ac", "2", "-frame_duration", "20",
		"-f", "ogg", "-page_duration", "20000", "-flush_packets", "1", "pipe:1")
	cmd := exec.CommandContext(ctx, "ffmpeg", args...)
	var complaint bytes.Buffer
	cmd.Stderr = &complaint
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	readOpus(bufio.NewReader(out), add)
	if err := cmd.Wait(); err != nil {
		if ctx.Err() == nil && complaint.Len() > 0 {
			log.Printf("ffmpeg: %.300s", complaint.String())
		}
		return err
	}
	return nil
}

func trackLength(ctx context.Context, path string) time.Duration {
	out, err := exec.CommandContext(ctx, "ffprobe", "-v", "error", "-show_entries", "format=duration", "-of", "csv=p=0", path).Output()
	if err != nil {
		return 0
	}
	seconds, err := strconv.ParseFloat(strings.TrimSpace(string(out)), 64)
	if err != nil {
		return 0
	}
	return time.Duration(seconds * float64(time.Second))
}

func readOpus(reader io.Reader, add func([]byte)) {
	for {
		_, segments, err := readOggPage(reader)
		if err != nil {
			return
		}
		for _, segment := range segments {
			if len(segment) > 0 && !bytes.HasPrefix(segment, []byte("OpusHead")) && !bytes.HasPrefix(segment, []byte("OpusTags")) {
				add(segment)
			}
		}
	}
}
