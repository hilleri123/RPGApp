package media

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/interceptor"
	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media/oggwriter"

	"rpg/internal/table/api"
	"rpg/internal/table/jingle"
)

var silence = []byte{0xf8, 0xff, 0xfe}

// ChunkFunc gets a finished chunk on disk; the callee owns the file from then on.
type ChunkFunc func(jitsiID, name string, started, ended time.Time, path string)

// NewFileFunc gives a path to record the next chunk into.
type NewFileFunc func() (string, error)

// Speech is recognised while the game goes on, so a chunk is cut at the first pause
// (ChunkPause) after ChunkReady. The model splits speech at pauses anyway: nothing is lost.
// After ChunkLate a short breath will do, and someone who never stops is cut at ChunkLength.
const (
	ChunkReady  = 20 * time.Second
	ChunkPause  = time.Second
	ChunkLate   = time.Minute
	ChunkBreath = 300 * time.Millisecond
	ChunkLength = 3 * time.Minute
)

// No packets for this long ends the chunk: the speaker went silent or muted the microphone.
const ChunkGap = 10 * time.Second

// Packets bigger than this carry speech; DTX and comfort noise are a few bytes. Used only when
// the bridge does not tell the loudness: a noisy microphone sends big packets all the time.
const voicedPayload = 10

// Loudness is in dB below the maximum. Room noise is around -66, speech around -20.
const (
	quietLevel = -55. // anything below is silence, however quiet the speaker is
	quietBelow = 25.  // and so is anything this much below the speaker's own voice
)

// A chunk with less speech than this (in packets of 20 ms, about one second) is dropped.
const minVoicedPackets = 50

var now = time.Now

type rtpSource interface {
	ReadRTP() (*rtp.Packet, interceptor.Attributes, error)
	SetReadDeadline(time.Time) error
	SSRC() webrtc.SSRC
}

type ProgressFunc func(jitsiID, name string, nbytes int64, seconds float64, replaced string)

// OpenFunc finds a track by the path the core knows it by and gives a local file.
type OpenFunc func(ctx context.Context, path string) (string, error)

// Call is everything the sound of one room needs from outside.
type Call struct {
	Audio      *atomic.Pointer[api.Audio] // what the session plays right now
	Open       OpenFunc
	Book       *Book
	NewFile    NewFileFunc
	OnChunk    ChunkFunc
	OnProgress ProgressFunc
	OnLink     func(up bool)
}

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

// Answer joins the sound of the room. The returned func leaves it and waits until the last
// chunks are handed over.
func (c Call) Answer(ctx context.Context, raw, from string) (jingle.Answer, uint32, func(), error) {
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
	var recording sync.WaitGroup
	closeAll := func() {
		cancel()
		_ = pc.Close()
		saved := make(chan struct{})
		go func() { recording.Wait(); close(saved) }()
		select {
		case <-saved:
		case <-time.After(5 * time.Second):
			log.Printf("запись не закрылась за 5 секунд")
		}
	}
	go play(callCtx, track, c.Audio, c.Open)
	book := c.Book
	book.Merge(raw)
	pc.OnTrack(func(remote *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		if remote.Codec().MimeType != webrtc.MimeTypeOpus {
			return
		}
		recording.Add(1)
		defer recording.Done()
		record(remote, book, offer.LevelID, c.NewFile, c.OnChunk, c.OnProgress)
	})
	pc.OnConnectionStateChange(func(state webrtc.PeerConnectionState) {
		log.Printf("звук комнаты: %s", state)
		if callCtx.Err() != nil {
			return
		}
		switch state {
		case webrtc.PeerConnectionStateConnected:
			c.OnLink(true)
		case webrtc.PeerConnectionStateFailed:
			c.OnLink(false)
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
	answer := jingle.ParseAnswerSDP(desc.SDP)
	answer.LevelID = offer.LevelID
	return answer, ssrc, closeAll, nil
}

// ear tells speech from background. The voice level rises slowly enough not to follow a click,
// and fades by 1 dB a second, so a speaker who moved away from the microphone is still heard.
type ear struct {
	levelID uint8
	voice   float64
}

// listen returns whether the packet has any sound at all and whether it is a pause in speech.
func (e *ear) listen(packet *rtp.Packet) (sound, pause bool) {
	raw := packet.GetExtension(e.levelID)
	if e.levelID == 0 || len(raw) == 0 {
		sound = len(packet.Payload) > voicedPayload
		return sound, !sound
	}
	level := -float64(raw[0] & 0x7f)
	e.voice = max(e.voice-0.02, min(level, e.voice+1), quietLevel)
	return level > quietLevel, level <= max(quietLevel, e.voice-quietBelow)
}

func isTimeout(err error) bool {
	var failure net.Error
	return errors.As(err, &failure) && failure.Timeout()
}

func record(remote rtpSource, book *Book, levelID uint8, newFile NewFileFunc, onChunk ChunkFunc, onProgress ProgressFunc) {
	ssrc := uint32(remote.SSRC())
	fallback := fmt.Sprintf("ssrc-%d", ssrc)
	var writer *oggwriter.OggWriter
	var path string
	var heard int64
	var voiced int
	hearing := ear{levelID: levelID, voice: quietLevel}
	started := now()
	last := started
	spoke := started // последний пакет с речью
	reported := started
	posted := ""
	logged := false
	discard := false
	var retry time.Time // места на диске нет: пробуем снова не на каждом пакете, а раз в 10 секунд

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
		_ = remote.SetReadDeadline(now().Add(ChunkGap))
		packet, _, err := remote.ReadRTP()
		if isTimeout(err) {
			finish(last) // человек замолчал: отдаём сказанное, не дожидаясь следующего слова
			continue
		}
		if err != nil {
			break
		}
		if discard {
			continue
		}
		id, name, skip := book.Identify(ssrc, fallback)
		if !logged {
			logged = true
			log.Printf("входящий звук ssrc %d, кто %q, громкость в пакетах: %v", ssrc, id, len(packet.GetExtension(levelID)) > 0)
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
		age, silent := at.Sub(started), at.Sub(spoke)
		// Короткое «да» в одиночку кусок не закрывает: оно слишком мало и было бы выброшено.
		paused := voiced >= minVoicedPackets && (silent >= ChunkGap ||
			age >= ChunkReady && silent >= ChunkPause || age >= ChunkLate && silent >= ChunkBreath)
		empty := voiced == 0 && silent >= ChunkGap // одна тишина: хранить нечего
		if writer != nil && (paused || empty || age >= ChunkLength || at.Sub(last) >= ChunkGap) {
			finish(last)
		}
		last = at
		if writer == nil {
			if at.Before(retry) {
				continue
			}
			path, err = newFile()
			if err != nil {
				log.Printf("файл записи: %v", err)
				retry = at.Add(10 * time.Second)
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
			spoke = at
			reported = at
			heard = 0
			voiced = 0
		}
		_ = writer.WriteRTP(packet)
		heard += int64(len(packet.Payload))
		sound, pause := hearing.listen(packet)
		if sound {
			voiced++
		}
		if !pause {
			spoke = at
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

func formatVolume(volume float64) string {
	return strconv.FormatFloat(volume, 'f', 3, 64)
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
