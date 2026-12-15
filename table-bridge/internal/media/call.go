package media

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/pion/interceptor"
	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"
	"github.com/pion/webrtc/v4/pkg/media/oggwriter"

	"table-bridge/internal/api"
	"table-bridge/internal/jingle"
)

var silence = []byte{0xf8, 0xff, 0xfe}

// ChunkFunc gets a finished chunk on disk; the callee owns the file from then on.
type ChunkFunc func(jitsiID, name string, started, ended time.Time, path string)

// NewFileFunc gives a path to record the next chunk into.
type NewFileFunc func() (string, error)

// ChunkLength is how much of one speaker goes into one file. Short chunks keep memory,
// uploads and recognition small; a long call no longer ends with one huge file per player.
var ChunkLength = 3 * time.Minute

// A pause longer than this starts a new chunk, so times inside a chunk stay true.
var ChunkGap = 10 * time.Second

// Packets bigger than this carry speech; DTX and comfort noise are a few bytes.
const voicedPayload = 10

// A chunk with less speech than this (in packets of 20 ms, about one second) is dropped.
const minVoicedPackets = 50

// VolumeSettle is how long the volume must stay put before the track is re-encoded.
var VolumeSettle = 1500 * time.Millisecond

var now = time.Now

type rtpSource interface {
	ReadRTP() (*rtp.Packet, interceptor.Attributes, error)
	SSRC() webrtc.SSRC
}

type ProgressFunc func(jitsiID, name string, nbytes int64, seconds float64, replaced string)

// iceServers adds the relay when it is set. Переговорка takes sound only from Russian
// addresses, and the HTTP proxy does not carry it, so a server abroad needs a relay.
func iceServers() []webrtc.ICEServer {
	servers := []webrtc.ICEServer{{URLs: []string{"stun:stun.l.google.com:19302"}}}
	if relay := os.Getenv("TABLE_RELAY_URL"); relay != "" {
		servers = append(servers, webrtc.ICEServer{
			URLs:       []string{relay},
			Username:   "table",
			Credential: os.Getenv("TABLE_RELAY_PASSWORD"),
		})
	}
	return servers
}

func Answer(ctx context.Context, raw, from string, audio *atomic.Pointer[api.Audio], book *Book, newFile NewFileFunc, onChunk ChunkFunc, onProgress ProgressFunc, onLink func(up bool)) (jingle.Answer, uint32, func(), error) {
	offer, err := jingle.ParseOffer(raw, from)
	if err != nil {
		return jingle.Answer{}, 0, nil, err
	}
	pc, err := webrtc.NewPeerConnection(webrtc.Configuration{
		ICEServers: iceServers(),
	})
	if err != nil {
		return jingle.Answer{}, 0, nil, err
	}
	track, err := webrtc.NewTrackLocalStaticSample(webrtc.RTPCodecCapability{
		MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2,
	}, "audio", "table")
	if err != nil {
		pc.Close()
		return jingle.Answer{}, 0, nil, err
	}
	sender, err := pc.AddTrack(track)
	if err != nil {
		pc.Close()
		return jingle.Answer{}, 0, nil, err
	}
	// Music lives as long as this call, not the whole table: a replaced call stops playing.
	callCtx, cancel := context.WithCancel(ctx)
	closeAll := func() {
		cancel()
		_ = pc.Close()
	}
	go play(callCtx, track, audio)
	if book == nil {
		book = NewBook()
	}
	book.Merge(raw)
	pc.OnTrack(func(remote *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		if remote.Codec().MimeType != webrtc.MimeTypeOpus {
			return
		}
		record(remote, book, newFile, onChunk, onProgress)
	})
	pc.OnConnectionStateChange(func(state webrtc.PeerConnectionState) {
		log.Printf("звук комнаты: %s", state)
		if onLink == nil || callCtx.Err() != nil {
			return
		}
		switch state {
		case webrtc.PeerConnectionStateConnected:
			onLink(true)
		case webrtc.PeerConnectionStateFailed:
			onLink(false)
		}
	})
	log.Printf("адреса видеомоста: %s", strings.Join(offer.Candidates, "; "))
	if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: jingle.OfferSDP(offer)}); err != nil {
		closeAll()
		return jingle.Answer{}, 0, nil, err
	}
	local, err := pc.CreateAnswer(nil)
	if err != nil {
		closeAll()
		return jingle.Answer{}, 0, nil, err
	}
	gather := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(local); err != nil {
		closeAll()
		return jingle.Answer{}, 0, nil, err
	}
	select {
	case <-gather:
	case <-time.After(4 * time.Second):
	}
	desc := pc.LocalDescription()
	var ssrc uint32
	params := sender.GetParameters()
	if len(params.Encodings) > 0 && params.Encodings[0].SSRC != 0 {
		ssrc = uint32(params.Encodings[0].SSRC)
	} else {
		_ = binary.Read(rand.Reader, binary.BigEndian, &ssrc)
	}
	book.SetSelf(ssrc)
	log.Printf("свой звук ssrc %d", ssrc)
	return jingle.ParseAnswerSDP(desc.SDP), ssrc, closeAll, nil
}

func record(remote rtpSource, book *Book, newFile NewFileFunc, onChunk ChunkFunc, onProgress ProgressFunc) {
	if onChunk == nil || book == nil || newFile == nil {
		return
	}
	ssrc := uint32(remote.SSRC())
	fallback := fmt.Sprintf("ssrc-%d", ssrc)
	var writer *oggwriter.OggWriter
	var path string
	var heard int64
	var voiced int
	started := now()
	last := started
	reported := started
	posted := ""
	logged := false
	discard := false

	drop := func() {
		if writer != nil {
			_ = writer.Close()
			os.Remove(path)
			writer = nil
		}
	}
	finish := func(ended time.Time) {
		if writer == nil {
			return
		}
		_ = writer.Close()
		writer = nil
		id, name, skip := book.Identify(ssrc, fallback)
		if skip || voiced < minVoicedPackets {
			os.Remove(path)
			return
		}
		onChunk(id, name, started, ended, path)
	}

	for {
		packet, _, err := remote.ReadRTP()
		if err != nil {
			break
		}
		if discard {
			continue
		}
		id, name, skip := book.Identify(ssrc, fallback)
		if !logged {
			logged = true
			log.Printf("входящий звук ssrc %d, кто %q", ssrc, id)
		}
		if skip {
			discard = true
			drop()
			if posted != "" && onProgress != nil {
				onProgress("", "", 0, 0, posted)
				posted = ""
			}
			continue
		}
		at := now()
		if writer != nil && (at.Sub(started) >= ChunkLength || at.Sub(last) >= ChunkGap) {
			finish(last)
		}
		last = at
		if writer == nil {
			path, err = newFile()
			if err != nil {
				log.Printf("файл записи: %v", err)
				continue
			}
			writer, err = oggwriter.New(path, 48000, 2)
			if err != nil {
				log.Printf("файл записи: %v", err)
				os.Remove(path)
				writer = nil
				continue
			}
			started = at
			reported = at
			heard = 0
			voiced = 0
		}
		_ = writer.WriteRTP(packet)
		heard += int64(len(packet.Payload))
		if len(packet.Payload) > voicedPayload {
			voiced++
		}
		if onProgress != nil && at.Sub(reported) >= 3*time.Second {
			reported = at
			replaced := ""
			if posted != "" && posted != id {
				replaced = posted
			}
			posted = id
			onProgress(id, name, heard, at.Sub(started).Seconds(), replaced)
		}
	}
	if discard {
		drop()
		return
	}
	finish(last)
}

func play(ctx context.Context, track *webrtc.TrackLocalStaticSample, audio *atomic.Pointer[api.Audio]) {
	var packets []media.Sample
	loaded := ""
	loadedPath := ""
	pending := ""
	var pendingSince time.Time
	for {
		current := audio.Load()
		key := ""
		path := ""
		if current != nil && current.Path != "" {
			path = current.Path
			key = current.Path + "|" + formatVolume(current.Volume)
		}
		if key != pending {
			pending = key
			pendingSince = now()
		}
		// A new track loads at once; a volume change waits until the slider stops,
		// so dragging it does not re-encode the whole track on every step.
		if key != loaded && (path != loadedPath || now().Sub(pendingSince) >= VolumeSettle) {
			loadedPath = path
			packets = nil
			loaded = key
			if current != nil && current.Path != "" {
				file, err := mediaFile(current.Path)
				if err != nil {
					log.Printf("музыка: %v", err)
				} else if opus, err := toOpus(file, current.Volume); err != nil {
					log.Printf("музыка: %v", err)
				} else {
					packets = opusPackets(opus)
					log.Printf("музыка: %s, %d пакетов", current.Path, len(packets))
				}
			}
		}
		sample := media.Sample{Data: silence, Duration: 20 * time.Millisecond}
		if current != nil && current.Playing && len(packets) > 0 {
			sample = packets[packetAt(packets, heardPosition(current), current.Loop)]
		}
		_ = track.WriteSample(sample)
		timer := time.NewTimer(sample.Duration)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func heardPosition(current *api.Audio) time.Duration {
	position := time.Duration(current.Position * float64(time.Second))
	if current.Playing && current.PositionAt != "" {
		if mark, err := parseMark(current.PositionAt); err == nil {
			position += time.Since(mark)
		}
	}
	if position < 0 {
		return 0
	}
	return position
}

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

func packetAt(packets []media.Sample, at time.Duration, loop bool) int {
	var total time.Duration
	for _, packet := range packets {
		total += packet.Duration
	}
	if total <= 0 {
		return 0
	}
	if loop {
		at %= total
	} else if at >= total {
		return len(packets) - 1
	}
	var walked time.Duration
	for i, packet := range packets {
		walked += packet.Duration
		if walked > at {
			return i
		}
	}
	return len(packets) - 1
}

func mediaFile(relative string) (string, error) {
	root := os.Getenv("MEDIA_ROOT")
	if root == "" {
		root = "/app/media"
	}
	root = filepath.Clean(root)
	clean := filepath.Clean(relative)
	if clean == "." || strings.HasPrefix(clean, "..") || filepath.IsAbs(clean) {
		return "", fmt.Errorf("трек вне каталога записей")
	}
	full := filepath.Join(root, clean)
	if rel, err := filepath.Rel(root, full); err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("трек вне каталога записей")
	}
	return full, nil
}

func toOpus(path string, volume float64) ([]byte, error) {
	if volume <= 0 {
		volume = 1
	}
	// Только звук: обложку альбома ffmpeg иначе кодирует как видео и съедает больше гигабайта.
	cmd := exec.Command("ffmpeg", "-nostdin", "-hide_banner", "-loglevel", "error", "-threads", "1", "-i", path,
		"-map", "0:a:0",
		"-filter:a", "volume="+formatVolume(volume),
		"-c:a", "libopus", "-ar", "48000", "-ac", "2", "-frame_duration", "20",
		"-f", "ogg", "-page_duration", "20000", "pipe:1")
	return cmd.Output()
}

func formatVolume(volume float64) string {
	return strconv.FormatFloat(volume, 'f', 3, 64)
}

func opusPackets(payload []byte) []media.Sample {
	reader := bytes.NewReader(payload)
	var packets []media.Sample
	var last uint64
	for {
		granule, segments, err := readOggPage(reader)
		if err != nil {
			break
		}
		audio := make([][]byte, 0, len(segments))
		for _, segment := range segments {
			if bytes.HasPrefix(segment, []byte("OpusHead")) || bytes.HasPrefix(segment, []byte("OpusTags")) {
				continue
			}
			if len(segment) > 0 {
				audio = append(audio, segment)
			}
		}
		span := 20 * time.Millisecond
		if granule > last && len(audio) > 0 {
			span = time.Duration((granule-last)*uint64(time.Second)/48000) / time.Duration(len(audio))
			last = granule
		}
		if span <= 0 || span > time.Second {
			span = 20 * time.Millisecond
		}
		for _, segment := range audio {
			packets = append(packets, media.Sample{Data: segment, Duration: span})
		}
	}
	return packets
}

func readOggPage(reader io.Reader) (uint64, [][]byte, error) {
	header := make([]byte, 27)
	if _, err := io.ReadFull(reader, header); err != nil {
		return 0, nil, err
	}
	if string(header[:4]) != "OggS" {
		return 0, nil, io.ErrUnexpectedEOF
	}
	granule := binary.LittleEndian.Uint64(header[6:14])
	table := make([]byte, header[26])
	if _, err := io.ReadFull(reader, table); err != nil {
		return 0, nil, err
	}
	var segments [][]byte
	var current []byte
	for _, size := range table {
		chunk := make([]byte, size)
		if _, err := io.ReadFull(reader, chunk); err != nil {
			return 0, nil, err
		}
		current = append(current, chunk...)
		if size < 255 {
			segments = append(segments, current)
			current = nil
		}
	}
	if len(current) > 0 {
		segments = append(segments, current)
	}
	return granule, segments, nil
}

func lastSlash(value string) int {
	for i := len(value) - 1; i >= 0; i-- {
		if value[i] == '/' {
			return i
		}
	}
	return -1
}
