package xmpp

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"table-bridge/internal/discover"
)

// fakeRoom answers every presence the way Prosody does: the bot's own presence comes back
// with code 110 each time, not only on entry.
func fakeRoom(t *testing.T) (*Session, *atomic.Int32, *atomic.Int32) {
	t.Helper()
	var presences, invites atomic.Int32
	up := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		say := func(xml string) { _ = conn.WriteMessage(websocket.TextMessage, []byte(xml)) }
		for {
			_, raw, err := conn.ReadMessage()
			if err != nil {
				return
			}
			xml := string(raw)
			switch {
			case strings.HasPrefix(xml, "<open"):
				say(`<iq type='result' id='bind1'><bind xmlns='urn:ietf:params:xml:ns:xmpp-bind'><jid>a@b/stol</jid></bind></iq>`)
			case strings.HasPrefix(xml, "<presence"):
				presences.Add(1)
				say(`<presence from='room@muc/Стол'><x xmlns='http://jabber.org/protocol/muc#user'><status code='110'/></x></presence>`)
			case strings.Contains(xml, "protocol/focus"):
				invites.Add(1)
			}
		}
	}))
	t.Cleanup(server.Close)
	session, err := Dial(discover.Config{Room: "room", MUC: "muc", Domain: "d",
		Websocket: "ws" + strings.TrimPrefix(server.URL, "http")}, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(session.Leave)
	return session, &presences, &invites
}

func TestTheBotDoesNotAnswerItsOwnPresence(t *testing.T) {
	session, presences, invites := fakeRoom(t)
	joined := 0
	music := false
	quiet := time.After(time.Second)
	for done := false; !done; {
		select {
		case event := <-session.Events:
			if event.Kind != "joined" {
				continue
			}
			joined++
			// Так делает основной цикл: на входе сообщает про микрофон.
			music = true
			if err := session.SetMuted(!music); err != nil {
				t.Fatal(err)
			}
		case <-quiet:
			done = true
		}
	}
	if joined != 1 || invites.Load() != 1 {
		t.Fatalf("вход %d раз, просьб о звуке %d", joined, invites.Load())
	}
	if got := presences.Load(); got != 2 {
		t.Fatalf("объявлений %d, нужно два: вход и включённый микрофон", got)
	}
	_ = session.SetMuted(false)
	_ = session.SetMuted(true)
	time.Sleep(200 * time.Millisecond)
	if got := presences.Load(); got != 3 {
		t.Fatalf("объявлений %d: повтор того же не уходит, а перемена уходит один раз", got)
	}
}

func TestALongAnswerGoesInOneFrame(t *testing.T) {
	first := make(chan byte, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		_, _, _ = conn.ReadMessage() // open
		head := make([]byte, 1)
		if _, err := conn.NetConn().Read(head); err == nil {
			first <- head[0]
		}
	}))
	defer server.Close()
	session, err := Dial(discover.Config{Domain: "d", Websocket: "ws" + strings.TrimPrefix(server.URL, "http")}, "")
	if err != nil {
		t.Fatal(err)
	}
	defer session.Leave()
	time.Sleep(100 * time.Millisecond)
	if err := session.send("<iq>" + strings.Repeat("a", 30000) + "</iq>"); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-first:
		if got != 0x81 {
			t.Fatalf("первый байт кадра %#x: сообщение разбито на части", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("кадр не пришёл")
	}
}

func TestAQuietBotKeepsTheConnectionAlive(t *testing.T) {
	every, dead := PingEvery, DeadAfter
	PingEvery, DeadAfter = 100*time.Millisecond, 600*time.Millisecond
	defer func() { PingEvery, DeadAfter = every, dead }()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			// Как Переговорка: молчишь слишком долго — соединение закрыто.
			_ = conn.SetReadDeadline(time.Now().Add(400 * time.Millisecond))
			_, raw, err := conn.ReadMessage()
			if err != nil {
				return
			}
			xml := string(raw)
			answer := ""
			switch {
			case strings.HasPrefix(xml, "<open"):
				answer = `<iq type='result' id='bind1'><bind xmlns='urn:ietf:params:xml:ns:xmpp-bind'><jid>a@b/stol</jid></bind></iq>`
			case strings.HasPrefix(xml, "<presence"):
				answer = `<presence from='room@muc/Стол'><x xmlns='http://jabber.org/protocol/muc#user'><status code='110'/></x></presence>`
			case strings.Contains(xml, "urn:xmpp:ping"):
				answer = `<iq type='result' id='` + attr(xml, "id") + `'/>`
			default:
				continue
			}
			_ = conn.WriteMessage(websocket.TextMessage, []byte(answer))
		}
	}))
	defer server.Close()
	session, err := Dial(discover.Config{Room: "room", MUC: "muc", Domain: "d",
		Websocket: "ws" + strings.TrimPrefix(server.URL, "http")}, "")
	if err != nil {
		t.Fatal(err)
	}
	defer session.Leave()
	quiet := time.After(2 * time.Second)
	for {
		select {
		case event, ok := <-session.Events:
			if !ok || event.Kind == "closed" {
				t.Fatalf("соединение оборвалось: %+v", event)
			}
		case <-quiet:
			return
		}
	}
}
