package room

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"rpg/internal/auth"
	"rpg/internal/table/api"
)

const (
	lobby = "lobby:1"
	game  = "session:1"
	link  = "https://peregovorka.mos.ru/room/abc"
)

// core — ядро, которое помнит, что ему сдали.
type core struct {
	mu      sync.Mutex
	states  map[string]api.State
	sounds  map[string]api.Room
	runs    map[string]runCopy
	records map[string]string
	fail    error
	refuse  string // этот заход ядро не принимает
}

func (c *core) States(rooms map[string]api.Room) (map[string]api.State, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sounds = rooms
	return c.states, c.fail
}

func (c *core) PutRun(id string, run any) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if id == c.refuse {
		return errors.New("422")
	}
	if c.fail == nil {
		c.runs[id] = run.(runCopy)
	}
	return c.fail
}

func (c *core) PutSegment(run, id, participant string, _, _ time.Time, path string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, p := range c.runs[run].Participants {
		if p.ID == participant && c.fail == nil {
			c.records[id] = p.Name + ":" + string(raw)
			return nil
		}
	}
	return errors.Join(c.fail, errors.New("участник неизвестен"))
}

func (c *core) set(do func(*core)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	do(c)
}

type bench struct {
	t     *testing.T
	dir   string
	store *Store
	core  *core
	desk  *Desk
	http  *httptest.Server
	mu    sync.Mutex
	most  int // сколько ботов сидело одновременно
	now   int
}

func newBench(t *testing.T) *bench {
	t.Helper()
	b := &bench{t: t, dir: t.TempDir(), core: &core{
		states: map[string]api.State{}, runs: map[string]runCopy{}, records: map[string]string{}}}
	b.open()
	return b
}

// open поднимает сервис на тех же файлах, как после перезапуска.
func (b *bench) open() {
	b.t.Helper()
	store, err := OpenStore(b.dir)
	if err != nil {
		b.t.Fatal(err)
	}
	b.store, b.desk = store, NewDesk(store, b.core, nil)
	b.desk.enter = func(ctx context.Context, s *seat, _ Room) {
		b.mu.Lock()
		b.now++
		b.most = max(b.most, b.now)
		b.mu.Unlock()
		_ = store.SetStatus(s.run.ID, "live", "")
		s.live.Store(true)
		<-ctx.Done()
		time.Sleep(20 * time.Millisecond)
		s.live.Store(false)
		b.mu.Lock()
		b.now--
		b.mu.Unlock()
	}
	server := &Server{Desk: b.desk, Origin: "https://site", Ticket: func(_ context.Context, raw string) (auth.Claims, error) {
		room, keep := strings.CutPrefix(raw, "keep ")
		if room == "" {
			return auth.Claims{}, errors.New("нет пропуска")
		}
		return auth.Claims{Room: room, Keep: keep}, nil
	}}
	b.http = httptest.NewServer(server.Handler())
	b.t.Cleanup(func() { b.http.Close(); store.Close() })
}

func (b *bench) must(err error) {
	b.t.Helper()
	if err != nil {
		b.t.Fatal(err)
	}
}

func (b *bench) call(ticket, method, path, body string) (int, roomView) {
	b.t.Helper()
	req, _ := http.NewRequest(method, b.http.URL+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+ticket)
	resp, err := http.DefaultClient.Do(req)
	b.must(err)
	defer resp.Body.Close()
	var view roomView
	raw, _ := io.ReadAll(resp.Body)
	_ = json.Unmarshal(raw, &view)
	return resp.StatusCode, view
}

// settle крутит циклы, пока боты не сядут так, как записано.
func (b *bench) settle() {
	b.t.Helper()
	for range 10 {
		b.must(b.desk.seatAll())
		time.Sleep(10 * time.Millisecond)
	}
}

func (b *bench) record(run, jitsi, name, sound string) {
	b.t.Helper()
	path, err := b.store.NewFile()
	b.must(err)
	b.must(os.WriteFile(path, []byte(sound), 0o644))
	end := time.Now()
	b.must(b.store.AddSegment(run, jitsi, name, end.Add(-2*time.Second), end, path))
}

func (b *bench) files() int {
	all, _ := filepath.Glob(filepath.Join(b.dir, "records", "*"))
	return len(all)
}

func (b *bench) latest(label string) Run {
	b.t.Helper()
	run, err := b.store.Latest(label)
	b.must(err)
	return run
}

func TestMasterControlsOnlyTheRoomOfTheTicket(t *testing.T) {
	b := newBench(t)
	if code, _ := b.call("", "GET", "/room", ""); code != 401 {
		t.Fatalf("без пропуска: %d", code)
	}
	if code, view := b.call("keep "+game, "GET", "/room", ""); code != 200 || view.Table != nil {
		t.Fatalf("пустая комната: %d %+v", code, view)
	}
	for body, want := range map[string]int{
		`{"music_enabled":true}`: 400, `{"room_url":"https://evil.example/room/x"}`: 400, `{`: 422,
	} {
		if code, _ := b.call("keep "+game, "PATCH", "/room", body); code != want {
			t.Errorf("%s: %d", body, code)
		}
	}
	code, view := b.call("keep "+game, "PATCH", "/room", `{"room_url":"`+link+`","password":"p","inside":true}`)
	if code != 200 || !view.Inside || !view.HasPassword || view.Table.Status != "joining" {
		t.Fatalf("вход: %d %+v", code, view)
	}
	b.settle()
	if _, view = b.call("keep "+game, "GET", "/room", ""); view.Table.Status != "live" {
		t.Fatalf("бот не в комнате: %+v", view.Table)
	}
	person, err := b.store.Participant(view.Table.ID, "r/a", "Аня")
	b.must(err)
	if code, _ = b.call("keep session:2", "PATCH", "/room/participants/"+person, `{"bind":"master"}`); code != 404 {
		t.Fatalf("чужой участник: %d", code)
	}
	if _, view = b.call("keep session:2", "GET", "/room", ""); view.Table != nil {
		t.Fatal("чужая комната видна")
	}
	// Пустой пароль стирает прежний, а правка без пароля его не трогает.
	if _, view = b.call("keep "+game, "PATCH", "/room", `{"music_enabled":true}`); !view.HasPassword || !view.Music {
		t.Fatalf("%+v", view)
	}
	if _, view = b.call("keep "+game, "PATCH", "/room", `{"inside":false}`); view.Inside {
		t.Fatal("бот остался")
	}
	b.settle()
	if run := b.latest(game); run.Status != "ready" || run.Left == nil {
		t.Fatalf("%+v", run)
	}
}

func TestSiteOnAnotherDomainMayCall(t *testing.T) {
	b := newBench(t)
	for origin, want := range map[string]string{"https://site": "https://site", "https://evil": ""} {
		req, _ := http.NewRequest("OPTIONS", b.http.URL+"/room", nil)
		req.Header.Set("Origin", origin)
		resp, err := http.DefaultClient.Do(req)
		b.must(err)
		resp.Body.Close()
		if got := resp.Header.Get("Access-Control-Allow-Origin"); got != want {
			t.Errorf("%s: %q", origin, got)
		}
	}
}

func TestChangedRoomNeverHoldsTwoBots(t *testing.T) {
	b := newBench(t)
	for _, code := range []string{"a", "b", "c", "c"} {
		b.call("keep "+game, "PATCH", "/room", `{"room_url":"https://peregovorka.mos.ru/room/`+code+`","inside":true}`)
		b.settle()
	}
	if b.most != 1 || b.now != 1 {
		t.Fatalf("ботов одновременно %d, сейчас %d", b.most, b.now)
	}
	runs, _ := b.store.runs("1 = 1")
	if len(runs) != 3 || runs[0].Status != "ready" || runs[2].Status != "live" {
		t.Fatalf("%+v", runs)
	}
}

func TestLobbyBecomesAGame(t *testing.T) {
	b := newBench(t)
	b.call(lobby, "PATCH", "/room", `{"room_url":"`+link+`","password":"p","music_enabled":true,"auto_connect":true}`)
	b.settle()
	trial := b.latest(lobby)
	b.record(trial.ID, "r/a", "Аня", "проба")
	_, view := b.call(lobby, "GET", "/room", "")
	if b.files() != 0 || view.Table.Bytes == 0 {
		t.Fatalf("пробная запись только считается: файлов %d, байт %d", b.files(), view.Table.Bytes)
	}
	b.core.states[lobby] = api.State{State: "moved", MovedTo: game}
	b.must(b.desk.ask())
	b.settle()
	room, err := b.store.Room(game)
	b.must(err)
	if !room.Keep || !room.Music || !room.Auto || room.Password != "p" || b.latest(game).Status != "live" {
		t.Fatalf("настройки не переехали: %+v", room)
	}
	if _, err := b.store.Room(lobby); !errors.Is(err, ErrNotFound) {
		t.Fatal("комната лобби осталась")
	}
	b.must(b.desk.deliver())
	if len(b.core.runs) != 1 {
		t.Fatalf("ядро узнало о пробе: %+v", b.core.runs)
	}
	// Музыку слышно в комнате — браузеры молчат.
	b.core.states = map[string]api.State{game: {State: "open", Audio: &api.Audio{Path: "a.mp3"}}}
	b.must(b.desk.ask())
	if !b.core.sounds[game].Music || b.desk.audioOf(game).Load().Path != "a.mp3" {
		t.Fatalf("%+v", b.core.sounds)
	}
}

func TestRecordingStaysUntilTheCoreHasIt(t *testing.T) {
	b := newBench(t)
	b.call("keep "+game, "PATCH", "/room", `{"room_url":"`+link+`","inside":true}`)
	b.settle()
	run := b.latest(game).ID
	b.record(run, "r/a", "Аня", "раз")
	b.record(run, "r/a", "Аня", "два")

	b.core.fail = errors.New("сайт лежит")
	if b.desk.deliver() == nil || b.files() != 2 {
		t.Fatalf("без связи запись должна ждать, файлов %d", b.files())
	}
	// Игра кончилась, пока связи нет, а сервис ещё и перезапустили.
	b.must(b.store.Stop(game))
	b.desk.Run(cancelled())
	b.http.Close()
	b.store.Close()
	b.open()
	b.must(b.store.Recover())
	b.settle()
	if b.files() != 2 || !strings.Contains(b.store.Warning(time.Now().Add(time.Hour)), "ждут отправки: 2") {
		t.Fatalf("файлов %d, предупреждение %q", b.files(), b.store.Warning(time.Now().Add(time.Hour)))
	}

	b.core.fail = nil
	b.must(b.desk.deliver())
	if b.core.runs[run].Waiting != 2 {
		t.Fatalf("ядро должно знать, что запись ещё в пути: %+v", b.core.runs[run])
	}
	b.must(b.desk.deliver())
	if last := b.core.runs[run]; last.Waiting != 0 || last.Status != "ready" || b.files() != 0 || len(b.core.records) != 2 {
		t.Fatalf("%+v, файлов %d, у ядра %v", last, b.files(), b.core.records)
	}
	b.core.states[game] = api.State{State: "closed"}
	b.must(b.desk.ask())
	if _, err := b.store.Room(game); !errors.Is(err, ErrNotFound) {
		t.Fatal("переданная комната закрытой игры больше не нужна")
	}
}

func TestChunkOfAnErasedRunIsDropped(t *testing.T) {
	b := newBench(t)
	b.call(lobby, "PATCH", "/room", `{"room_url":"`+link+`","inside":true}`)
	run := b.latest(lobby).ID
	b.must(b.store.EraseRun(run))
	b.record(run, "a", "Аня", "раз")
	if b.files() != 0 {
		t.Fatalf("файлов %d", b.files())
	}
}

func TestOneStuckRecordingDoesNotHoldTheOthers(t *testing.T) {
	b := newBench(t)
	for _, label := range []string{game, "session:2"} {
		b.call("keep "+label, "PATCH", "/room", `{"room_url":"`+link+`","inside":true}`)
	}
	b.settle()
	stuck, fine := b.latest(game).ID, b.latest("session:2").ID
	b.record(stuck, "r/a", "Аня", "раз")
	b.record(fine, "r/b", "Борис", "пропал")
	gone, err := b.store.Segments(fine)
	b.must(err)
	b.must(os.Remove(b.store.Path(gone[0])))
	b.record(fine, "r/b", "Борис", "два")

	b.core.refuse = stuck
	if err := b.desk.deliver(); err == nil || !strings.Contains(err.Error(), stuck) {
		t.Fatalf("беду надо назвать: %v", err)
	}
	if len(b.core.records) != 1 || b.files() != 1 {
		t.Fatalf("у ядра %v, файлов %d", b.core.records, b.files())
	}
	b.core.refuse = ""
	b.must(b.desk.deliver())
	if len(b.core.records) != 2 || b.files() != 0 {
		t.Fatalf("у ядра %v, файлов %d", b.core.records, b.files())
	}
}

func cancelled() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}

func TestClosedGameIsNotForgottenBeforeDelivery(t *testing.T) {
	b := newBench(t)
	b.call("keep "+game, "PATCH", "/room", `{"room_url":"`+link+`","inside":true}`)
	b.settle()
	b.record(b.latest(game).ID, "r/a", "Аня", "раз")
	b.core.states[game] = api.State{State: "closed"}
	b.must(b.desk.ask())
	b.settle()
	b.must(b.desk.ask())
	if b.files() != 1 || b.now != 0 {
		t.Fatalf("файлов %d, ботов %d", b.files(), b.now)
	}
}

func TestInterruptedGameLeavesNothing(t *testing.T) {
	b := newBench(t)
	b.call("keep "+game, "PATCH", "/room", `{"room_url":"`+link+`","inside":true}`)
	b.settle()
	b.record(b.latest(game).ID, "r/a", "Аня", "раз")
	b.core.fail = api.ErrGone
	b.must(b.desk.deliver())
	b.settle()
	if b.files() != 0 || b.now != 0 {
		t.Fatalf("файлов %d, ботов %d", b.files(), b.now)
	}
}

func TestBotReturnsAfterRestart(t *testing.T) {
	b := newBench(t)
	b.call("keep "+game, "PATCH", "/room", `{"room_url":"`+link+`","inside":true}`)
	b.settle()
	run := b.latest(game).ID
	ctx, cancel := context.WithCancel(context.Background())
	over := make(chan struct{})
	go func() { b.desk.Run(ctx); close(over) }()
	cancel()
	<-over
	if b.now != 0 {
		t.Fatal("бот остался в комнате")
	}
	b.http.Close()
	b.store.Close()
	b.open()
	b.settle()
	if again := b.latest(game); again.ID != run || again.Status != "live" || b.now != 1 {
		t.Fatalf("%+v, ботов %d", again, b.now)
	}
}

func TestPeopleAreRecognisedByName(t *testing.T) {
	b := newBench(t)
	b.must(b.store.SaveRoom(Room{Label: game, URL: link, Keep: true}))
	b.must(b.store.Start(game, false))
	first := b.latest(game).ID
	id, err := b.store.Participant(first, "r/1", "ssrc-5")
	b.must(err)
	same, _ := b.store.Participant(first, "r/1", "Аня")
	later, _ := b.store.Participant(first, "r/1", "deadbeef")
	if same != id || later != id {
		t.Fatal("участник раздвоился")
	}
	_, _ = b.store.Participant(first, "r/focus", "focus")
	b.must(b.store.Bind(game, id, "character:7", "Бран"))
	b.must(b.store.Start(game, true))
	second := b.latest(game).ID
	_, err = b.store.Participant(second, "r/2", "АНЯ ")
	b.must(err)
	for _, run := range []string{first, second} {
		people, err := b.store.Participants(run)
		b.must(err)
		if len(people) != 1 || people[0].Bind != "character:7" || people[0].BindLabel != "Бран" {
			t.Fatalf("%+v", people)
		}
	}
	// Временный голос, у которого нашёлся хозяин, исчезает; тот, за кем запись, остаётся.
	b.must(b.store.Progress(second, "ssrc-9", "ssrc-9", 10, 1))
	b.must(b.store.Replaced(second, "ssrc-9"))
	b.record(second, "r/2", "Аня", "раз")
	b.must(b.store.Replaced(second, "r/2"))
	if people, _ := b.store.Participants(second); len(people) != 1 || people[0].Seconds != 2 {
		t.Fatalf("%+v", people)
	}
}

func TestFullDisk(t *testing.T) {
	b := newBench(t)
	real := free
	t.Cleanup(func() { free = real })
	for left, want := range map[uint64]string{1 << 40: "", 1 << 30: "осталось 1.0 ГБ", 1 << 20: "речь не пишется"} {
		free = func(string) (uint64, error) { return left, nil }
		if got := b.store.Warning(time.Now()); !strings.Contains(got, want) || (want == "") != (got == "") {
			t.Errorf("%d: %q", left, got)
		}
	}
	free = func(string) (uint64, error) { return 1 << 20, nil }
	if _, err := b.store.NewFile(); err == nil {
		t.Fatal("запись пошла на полный диск")
	}
}

func TestCoreClient(t *testing.T) {
	var sent bytes.Buffer
	answer := `{"sha256":"x"}`
	status, tokens := 200, 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/auth/token" {
			tokens++
			_, _ = io.WriteString(w, `{"access_token":"t","expires_in":3600}`)
			return
		}
		sent.Reset()
		_, _ = io.Copy(&sent, r.Body)
		if r.ContentLength != 4 || r.URL.Query().Get("participant_id") != "p" {
			t.Errorf("длина %d, запрос %s", r.ContentLength, r.URL)
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, answer)
	}))
	defer server.Close()
	path := filepath.Join(t.TempDir(), "a.ogg")
	_ = os.WriteFile(path, []byte("OggS"), 0o644)
	client := api.New(server.URL, server.URL, "s")
	put := func() error { return client.PutSegment("r", "s", "p", time.Now(), time.Now(), path) }
	if put() == nil || sent.String() != "OggS" {
		t.Fatal("испорченная копия принята за целую")
	}
	answer = `{"sha256":"6bbd60cd24dba4ee5b6e2a1ed82da6f8ba44fa0d18f39eec7f3fdb3cf5a7ae34"}`
	status = 410
	if err := put(); !errors.Is(err, api.ErrGone) {
		t.Fatal(err)
	}
	status = 401
	if put() == nil {
		t.Fatal("отказ принят за успех")
	}
	status = 503
	if put() == nil || tokens != 2 {
		t.Fatalf("после отказа нужен новый токен, взято %d", tokens)
	}
}
