package media

import (
	"net"
	"testing"
	"time"

	"github.com/pion/ice/v4"
	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"
)

// Настоящее соединение: чтение, прерванное по таймеру, продолжается со следующего слова.
func TestReadGoesOnAfterSilence(t *testing.T) {
	// Только локальный адрес: среди докерных сетей соединение ищется десятки секунд.
	var local webrtc.SettingEngine
	local.SetIncludeLoopbackCandidate(true)
	local.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
	local.SetIPFilter(net.IP.IsLoopback)
	local.SetICEMulticastDNSMode(ice.MulticastDNSModeDisabled)
	rtc := webrtc.NewAPI(webrtc.WithSettingEngine(local))
	speaker, err := rtc.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	defer speaker.Close()
	listener, err := rtc.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	track, err := webrtc.NewTrackLocalStaticSample(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus}, "a", "a")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := speaker.AddTrack(track); err != nil {
		t.Fatal(err)
	}

	heard, silences := make(chan struct{}, 1000), make(chan struct{}, 1000)
	listener.OnTrack(func(remote *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		for {
			_ = remote.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
			_, _, err := remote.ReadRTP()
			switch {
			case isTimeout(err):
				silences <- struct{}{}
			case err != nil:
				return
			default:
				heard <- struct{}{}
			}
		}
	})
	up := make(chan struct{}, 10)
	speaker.OnConnectionStateChange(func(state webrtc.PeerConnectionState) {
		if state == webrtc.PeerConnectionStateConnected {
			up <- struct{}{}
		}
	})
	connect(t, speaker, listener)
	select {
	case <-up:
	case <-time.After(30 * time.Second):
		t.Fatal("соединения нет")
	}

	say := func() {
		t.Helper()
		for range 250 {
			_ = track.WriteSample(media.Sample{Data: []byte{0x78, 1, 2, 3}, Duration: 20 * time.Millisecond})
			select {
			case <-heard:
				return
			case <-time.After(20 * time.Millisecond):
			}
		}
		t.Fatal("звук не дошёл")
	}
	say()
	for range 3 {
		select {
		case <-silences:
		case <-time.After(5 * time.Second):
			t.Fatal("тишина не замечена")
		}
	}
	say()
}

func connect(t *testing.T, from, to *webrtc.PeerConnection) {
	t.Helper()
	exchange := func(side *webrtc.PeerConnection, make func() (webrtc.SessionDescription, error), other *webrtc.PeerConnection) {
		ready := webrtc.GatheringCompletePromise(side)
		sdp, err := make()
		if err == nil {
			err = side.SetLocalDescription(sdp)
		}
		<-ready
		if err == nil {
			err = other.SetRemoteDescription(*side.LocalDescription())
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	exchange(from, func() (webrtc.SessionDescription, error) { return from.CreateOffer(nil) }, to)
	exchange(to, func() (webrtc.SessionDescription, error) { return to.CreateAnswer(nil) }, from)
}
