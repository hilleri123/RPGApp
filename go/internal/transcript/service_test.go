package transcript

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	amqp "github.com/rabbitmq/amqp091-go"
)

// Тесты идут на настоящих Postgres и RabbitMQ: своя база и свой vhost, дев-данные не трогают.
//
//	TRANSCRIPT_TEST_DSN="host=localhost port=6603 user=postgres"  пароль — в PGPASSWORD
//	TRANSCRIPT_TEST_RABBIT="rpg:rpg@localhost:6607"               управление ждёт на порту 6608
const testPlace = "transcript_gotest"

var prepare = sync.OnceValue(func() error {
	ctx := context.Background()
	db, err := pgx.Connect(ctx, os.Getenv("TRANSCRIPT_TEST_DSN")+" dbname=postgres")
	if err != nil {
		return err
	}
	defer db.Close(ctx)
	for _, sql := range []string{"DROP DATABASE IF EXISTS " + testPlace + " WITH (FORCE)", "CREATE DATABASE " + testPlace} {
		if _, err := db.Exec(ctx, sql); err != nil {
			return err
		}
	}
	who, host, _ := strings.Cut(os.Getenv("TRANSCRIPT_TEST_RABBIT"), "@")
	user, password, _ := strings.Cut(who, ":")
	host, _, _ = strings.Cut(host, ":")
	for path, body := range map[string]string{
		"vhosts/" + testPlace:                   "{}",
		"permissions/" + testPlace + "/" + user: `{"configure":".*","write":".*","read":".*"}`,
	} {
		for try := 0; ; try++ { // права можно дать, только когда vhost уже есть
			req, _ := http.NewRequest(http.MethodPut, "http://"+host+":6608/api/"+path, strings.NewReader(body))
			req.SetBasicAuth(user, password)
			req.Header.Set("Content-Type", "application/json")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				return err
			}
			resp.Body.Close()
			if resp.StatusCode < 300 {
				break
			} else if try > 20 {
				return fmt.Errorf("%s: %s", path, resp.Status)
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	return nil
})

type bench struct {
	t       *testing.T
	store   *Store
	builder *Builder
	http    *httptest.Server
	rabbit  string
	stop    func()

	course   atomic.Pointer[string] // ответ ядра; nil — ядро лежит
	asked    atomic.Int32
	compiled atomic.Int32
	mu       sync.Mutex
	sources  []string
}

func newBench(t *testing.T) *bench {
	t.Helper()
	if os.Getenv("TRANSCRIPT_TEST_DSN") == "" || os.Getenv("TRANSCRIPT_TEST_RABBIT") == "" {
		t.Skip("нет TRANSCRIPT_TEST_DSN и TRANSCRIPT_TEST_RABBIT")
	}
	if err := prepare(); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	store, err := Open(ctx, os.Getenv("TRANSCRIPT_TEST_DSN")+" dbname="+testPlace, "transcript", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(ctx, `TRUNCATE game, outbox, helper CASCADE`); err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	b := &bench{t: t, store: store, rabbit: "amqp://" + os.Getenv("TRANSCRIPT_TEST_RABBIT") + "/" + testPlace, stop: func() {}}
	b.setCourse(`{"title":"Игра","entries":[{"at":"2026-12-16T18:05:00Z","kind":"note","text":"Лагерь"}],
		"voices":{"master":{"name":"Мастер","color":"4A4A4A"}},"marks":[{"at":"2026-12-16T17:00:00Z","game_time":"вечер"}],
		"recipients":{"telegram_ids":[11,22]}}`)
	b.builder = NewBuilder(store, &Core{}, true, time.Hour, log)
	b.builder.Course = func(context.Context, string) ([]byte, error) {
		b.asked.Add(1)
		if answer := b.course.Load(); answer != nil {
			return []byte(*answer), nil
		}
		return nil, errors.New("ядро не отвечает")
	}
	b.builder.Compile = func(_ context.Context, source string) ([]byte, error) {
		b.compiled.Add(1)
		b.mu.Lock()
		defer b.mu.Unlock()
		b.sources = append(b.sources, source)
		return []byte("%PDF"), nil
	}
	scopes := func(_ context.Context, token string) ([]string, error) {
		if token == "" {
			return nil, errors.New("нет токена")
		}
		return []string{token}, nil // в тестах токен и есть право
	}
	b.http = httptest.NewServer((&Server{Store: store, Scopes: scopes, Log: log}).Handler())
	connection, err := amqp.Dial(b.rabbit)
	if err != nil {
		t.Fatal(err)
	}
	channel, _ := connection.Channel()
	for _, queue := range []string{EventsQueue, EventsQueue + retrySuffix, EventsQueue + deadSuffix, ReportsQueue} {
		_, _ = channel.QueueDelete(queue, false, false, false)
		if channel.IsClosed() {
			channel, _ = connection.Channel()
		}
	}
	connection.Close()
	t.Cleanup(func() { b.stop(); b.http.Close(); store.Close() })
	return b
}

func (b *bench) setCourse(course string) { b.course.Store(&course) }

// start поднимает сервис; b.stop останавливает его, как остановка контейнера.
func (b *bench) start() {
	ctx, cancel := context.WithCancel(context.Background())
	broker := &Broker{URL: b.rabbit, Store: b.store, Handle: b.builder.Handle, Failed: b.builder.Failed,
		RetryAfter: 20 * time.Millisecond, Log: b.builder.Log}
	done := make(chan struct{})
	go func() { defer close(done); broker.Run(ctx) }()
	b.stop = sync.OnceFunc(func() { cancel(); <-done })
}

func (b *bench) call(scope, method, path string, body any, want int) []byte {
	b.t.Helper()
	var reader io.Reader
	switch body := body.(type) {
	case nil:
	case []byte:
		reader = bytes.NewReader(body)
	default:
		raw, _ := json.Marshal(body)
		reader = bytes.NewReader(raw)
	}
	req, _ := http.NewRequest(method, b.http.URL+path, reader)
	req.Header.Set("Authorization", "Bearer "+scope)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		b.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != want {
		b.t.Fatalf("%s %s: %d %s, ждали %d", method, path, resp.StatusCode, raw, want)
	}
	return raw
}

func decode[T any](t *testing.T, raw []byte) T {
	t.Helper()
	var out T
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("%v: %s", err, raw)
	}
	return out
}

// say отправляет событие так, как это делает ядро.
func (b *bench) say(event, session string) {
	b.t.Helper()
	if err := b.store.tx(context.Background(), func(tx pgx.Tx) error {
		return step(context.Background(), tx, event, session)
	}); err != nil {
		b.t.Fatal(err)
	}
}

func (b *bench) report(session string) Report {
	b.t.Helper()
	return decode[Report](b.t, b.call("transcript", "GET", "/games/"+session+"/report", nil, 200))
}

func (b *bench) until(what string, check func() bool) {
	b.t.Helper()
	for deadline := time.Now().Add(15 * time.Second); !check(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			b.t.Fatal("не дождались: " + what)
		}
	}
}

func (b *bench) status(session, want string) {
	b.t.Helper()
	b.until("итоги "+want, func() bool { return b.report(session).Status == want })
}

// calm ждёт, пока все события разойдутся.
func (b *bench) calm() {
	b.t.Helper()
	b.until("тишина", func() bool {
		var left int
		_ = b.store.db.QueryRow(context.Background(), `SELECT count(*) FROM outbox`).Scan(&left)
		return left == 0 && b.depth(EventsQueue) == 0 && b.depth(EventsQueue+retrySuffix) == 0
	})
	time.Sleep(50 * time.Millisecond) // последнее событие могло уже покинуть очередь, но ещё выполняться
}

func (b *bench) depth(queue string) int { return len(b.peek(queue)) }

// peek читает очередь и возвращает всё обратно.
func (b *bench) peek(queue string) []amqp.Delivery {
	b.t.Helper()
	connection, err := amqp.Dial(b.rabbit)
	if err != nil {
		b.t.Fatal(err)
	}
	defer connection.Close()
	channel, _ := connection.Channel()
	var out []amqp.Delivery
	for {
		message, found, err := channel.Get(queue, false)
		if err != nil || !found {
			return out
		}
		out = append(out, message)
	}
}

func (b *bench) run(session, run, person, status string, waiting int) map[string]any {
	return map[string]any{
		"label": "session:" + session, "room_url": "https://room", "status": status, "created_at": "2026-12-16T18:00:00Z",
		"segments_waiting": waiting,
		"participants":     []map[string]string{{"id": person, "jitsi_id": "j", "display_name": "Ведущий", "bind": "master"}},
	}
}

// record — заход с записью: два куска по минуте, один говорящий.
func (b *bench) record(session, status string) (run string, segments []string) {
	b.t.Helper()
	run, person := uuid.NewString(), uuid.NewString()
	b.call("table", "PUT", "/runs/"+run, b.run(session, run, person, "live", 2), 200)
	for i := range 2 {
		segments = append(segments, b.segment(run, person, fmt.Appendf(nil, "OggS%d", i), i, 200))
	}
	b.call("table", "PUT", "/runs/"+run, b.run(session, run, person, status, 0), 200)
	return run, segments
}

func (b *bench) segment(run, person string, data []byte, minute, want int) string {
	b.t.Helper()
	id := uuid.NewString()
	start := time.Date(2026, 12, 16, 18, minute, 0, 0, time.UTC)
	raw := b.call("table", "PUT", "/runs/"+run+"/segments/"+id+"?"+url.Values{
		"participant_id": {person}, "started_at": {start.Format(time.RFC3339Nano)},
		"ended_at": {start.Add(time.Minute).Format(time.RFC3339Nano)}}.Encode(), data, want)
	if sum := sha256.Sum256(data); want == 200 && !strings.Contains(string(raw), hex.EncodeToString(sum[:])) {
		b.t.Fatalf("хеш не сошёлся: %s", raw)
	}
	return id
}

func (b *bench) claim(kind string) string {
	b.t.Helper()
	job := decode[*struct{ ID string }](b.t, b.call("ai-jobs", "POST", "/helper/"+kind+"/claim", nil, 200))
	if job == nil {
		return ""
	}
	return job.ID
}

func (b *bench) give(kind, id, result string, want int) {
	b.t.Helper()
	b.call("ai-jobs", "POST", "/helper/"+kind+"/"+id+"/result", []byte(result), want)
}

func (b *bench) sql(query string, args ...any) {
	b.t.Helper()
	if _, err := b.store.db.Exec(context.Background(), query, args...); err != nil {
		b.t.Fatal(err)
	}
}

// ── Весь путь ───────────────────────────────────────────────────────────────

func TestReportGoesThroughEveryStep(t *testing.T) {
	b := newBench(t)
	b.start()
	session := uuid.NewString()
	run, segments := b.record(session, "live")
	if b.report(session).Status != "" {
		t.Fatal("игра идёт, а итоги уже заказаны")
	}
	b.say(SessionFinished, session)
	b.status(session, "waiting")
	if b.claim("recaps") != "" {
		t.Fatal("пересказывать рано: речь не распознана")
	}

	first := b.claim("segments")
	if first != segments[0] {
		t.Fatalf("первым нужен более ранний кусок, взят %s", first)
	}
	if got := b.call("ai-jobs", "GET", "/helper/segments/"+first+"/audio", nil, 200); string(got) != "OggS0" {
		t.Fatalf("не та запись: %q", got)
	}
	b.give("segments", first, `{"phrases":[{"start_ms":1500,"end_ms":4000,"text":"Орк падает."}]}`, 200)
	b.give("segments", first, `{"phrases":[{"text":"дубль"}]}`, 409)
	b.give("segments", b.claim("segments"), `{"phrases":[]}`, 200)
	b.calm()
	if got := b.report(session).Status; got != "waiting" {
		t.Fatalf("бот ещё в комнате, запись не кончилась, а итоги %q", got)
	}
	runs := decode[map[string][]Run](t, b.call("transcript", "GET", "/runs?session="+session, nil, 200))[session]
	person := runs[0].Participants[0].ID
	b.call("table", "PUT", "/runs/"+run, b.run(session, run, person, "ready", 0), 200)
	b.status(session, "recap")

	job := decode[RecapJob](t, b.call("ai-jobs", "POST", "/helper/recaps/claim", nil, 200))
	if job.ID != session || !strings.Contains(job.System, "летописец") || job.Source != "Мастер: Орк падает.\n[Лагерь]" {
		t.Fatalf("задание на пересказ: %+v", job)
	}
	b.give("recaps", session, `{"text":" Герои взяли лагерь. "}`, 200)
	b.give("recaps", session, `{"text":"дубль"}`, 409)
	b.status(session, "ready")
	if source := b.sources[0]; !strings.Contains(source, "Герои взяли лагерь.") || !strings.Contains(source, "{21:00 · вечер}{Орк падает.}") {
		t.Fatalf("в документе нет пересказа или речи:\n%s", source)
	}

	// Любое событие может прийти ещё раз: второй сборки и второго письма быть не должно.
	for _, event := range []string{SessionFinished, RecordingReady, SpeechReady, RecapReady, ReportCheck} {
		b.say(event, session)
	}
	b.calm()
	letters := b.peek(ReportsQueue)
	if len(letters) != 1 || b.compiled.Load() != 1 || b.asked.Load() != 1 {
		t.Fatalf("писем %d, сборок %d, вопросов ядру %d", len(letters), b.compiled.Load(), b.asked.Load())
	}
	letter := decode[ReportEvent](t, letters[0].Body)
	if letter.FileName != "Игра.pdf" || letter.Caption != "Итоги игры «Игра»" || len(letter.TelegramIDs) != 2 {
		t.Fatalf("письмо боту: %+v", letter)
	}

	place := "/builds/" + letter.Build
	if got := b.call("reports", "GET", place+"/report.pdf", nil, 200); string(got) != "%PDF" {
		t.Fatalf("боту отдан не PDF: %q", got)
	}
	send := func() bool {
		return decode[map[string]bool](t, b.call("reports", "PUT", place+"/deliveries/-100", nil, 200))["send"]
	}
	if !send() || send() {
		t.Fatal("в один чат PDF уходит ровно раз")
	}
	b.call("reports", "DELETE", place+"/deliveries/-100", nil, 200)
	if !send() {
		t.Fatal("после сбоя Telegram нужна ещё попытка")
	}
	b.call("reports", "POST", place+"/sent", nil, 200)
	if got := b.report(session); got.Status != "sent" || got.Sent == nil || got.HelperSeen == nil {
		t.Fatalf("после рассылки: %+v", got)
	}
}

// ── Остановки посреди сборки ────────────────────────────────────────────────

func TestNothingIsLostWhileTheBrokerIsDown(t *testing.T) {
	b := newBench(t)
	alive := b.rabbit
	b.rabbit = "amqp://rpg:rpg@127.0.0.1:1/"
	b.start()
	session := uuid.NewString()
	b.call("transcript", "POST", "/games/"+session+"/report?now=1", nil, 200)
	time.Sleep(50 * time.Millisecond)
	if got := b.report(session).Status; got != "waiting" {
		t.Fatal(got)
	}
	b.stop()
	b.rabbit = alive
	b.start()
	b.status(session, "ready")
	b.calm()
	if got := b.depth(ReportsQueue); got != 1 {
		t.Fatalf("писем %d", got)
	}
}

func TestServiceStoppedWhileBuildingFinishesAfterRestart(t *testing.T) {
	b := newBench(t)
	building := make(chan struct{}, 1)
	compile := b.builder.Compile
	b.builder.Compile = func(ctx context.Context, _ string) ([]byte, error) {
		building <- struct{}{}
		<-ctx.Done()
		return nil, ctx.Err()
	}
	b.start()
	session := uuid.NewString()
	b.call("transcript", "POST", "/games/"+session+"/report?now=1", nil, 200)
	<-building
	b.stop()
	if got := b.report(session).Status; got != "building" {
		t.Fatalf("остановка не ошибка, а итоги %q", got)
	}
	b.builder.Compile = compile
	b.start()
	b.status(session, "ready")
	b.calm()
	if got := b.depth(ReportsQueue); got != 1 {
		t.Fatalf("писем %d", got)
	}
}

func TestCoreIsAskedAgainAndThenTheMasterSeesTheError(t *testing.T) {
	b := newBench(t)
	course := b.course.Swap(nil)
	b.start()
	short, long := uuid.NewString(), uuid.NewString()
	b.say(SessionFinished, short)
	b.until("ядро спросили дважды", func() bool { return b.asked.Load() >= 2 })
	b.course.Store(course)
	b.status(short, "recap")

	b.course.Store(nil)
	b.say(SessionFinished, long)
	b.status(long, "error")
	if got := b.report(long); !strings.Contains(got.Error, "ядро не отвечает") {
		t.Fatalf("мастер не увидит причину: %+v", got)
	}
	b.calm()
	if dead := b.peek(EventsQueue + deadSuffix); len(dead) != 1 || decode[Event](t, dead[0].Body).SessionID != long {
		t.Fatalf("в очереди несделанного %d", len(dead))
	}
	b.course.Store(course)
	b.call("transcript", "POST", "/games/"+long+"/report?now=1", nil, 200)
	b.status(long, "ready")
}

func TestBrokenDocumentIsNotBuiltAgain(t *testing.T) {
	b := newBench(t)
	b.builder.Compile = func(context.Context, string) ([]byte, error) {
		b.compiled.Add(1)
		return nil, permanentError{errors.New("xelatex не собрал PDF")}
	}
	b.start()
	session := uuid.NewString()
	b.call("transcript", "POST", "/games/"+session+"/report?now=1", nil, 200)
	b.status(session, "error")
	b.calm()
	if b.compiled.Load() != 1 {
		t.Fatalf("сборок %d", b.compiled.Load())
	}
	b.call("transcript", "GET", "/games/"+session+"/report.pdf", nil, 404)
}

func TestReportOrderedAgainWhileBuilding(t *testing.T) {
	b := newBench(t)
	compile := b.builder.Compile
	var once sync.Once
	session := uuid.NewString()
	b.builder.Compile = func(ctx context.Context, source string) ([]byte, error) {
		once.Do(func() { b.call("transcript", "POST", "/games/"+session+"/report?now=1", nil, 200) })
		return compile(ctx, source)
	}
	b.start()
	b.call("transcript", "POST", "/games/"+session+"/report?now=1", nil, 200)
	b.status(session, "ready")
	b.calm()
	if b.compiled.Load() != 2 || b.depth(ReportsQueue) != 1 {
		t.Fatalf("сборок %d, писем %d: прежняя сборка рассылаться не должна", b.compiled.Load(), b.depth(ReportsQueue))
	}
}

// ── Сколько ждать ───────────────────────────────────────────────────────────

func TestReportDoesNotWaitForever(t *testing.T) {
	b := newBench(t)
	b.start()
	session := uuid.NewString()
	b.record(session, "live")
	b.say(SessionFinished, session)
	b.calm()
	check := func() {
		b.sql(`UPDATE game SET checked_at = now() - interval '11 minutes'`)
		if err := b.store.CheckWaiting(context.Background(), 10*time.Minute); err != nil {
			t.Fatal(err)
		}
		b.calm()
	}
	check()
	b.status(session, "waiting")
	b.sql(`UPDATE game SET requested_at = now() - interval '61 minutes'`)
	check()
	b.status(session, "ready")
}

func TestServerWithoutAHelperBuildsAtOnce(t *testing.T) {
	b := newBench(t)
	b.builder.Helper = false
	b.start()
	session := uuid.NewString()
	b.record(session, "ready")
	b.say(SessionFinished, session)
	b.status(session, "ready")
}

func TestEmptyGameAndGameWithoutReaders(t *testing.T) {
	b := newBench(t)
	b.start()
	empty, quiet := uuid.NewString(), uuid.NewString()
	b.setCourse(`{"title":"Пусто"}`)
	b.say(SessionFinished, empty)
	b.status(empty, "empty")
	b.setCourse(`{"title":"Тихо","characters":[{"name":"Жук","color":"E81111"}]}`)
	b.say(SessionFinished, quiet)
	b.status(quiet, "ready")
	b.calm()
	if got := b.depth(ReportsQueue); got != 0 {
		t.Fatalf("слать некому, а писем %d", got)
	}
}

func TestRecapThatNeverWorksIsSkipped(t *testing.T) {
	b := newBench(t)
	b.start()
	session := uuid.NewString()
	b.say(SessionFinished, session)
	b.status(session, "recap")
	for range 5 { // возврат работы попыткой не считается
		if b.claim("recaps") != session {
			t.Fatal("работа не вернулась")
		}
		b.give("recaps", session, `{"release":true}`, 200)
	}
	if b.claim("recaps") != session || b.claim("recaps") != "" {
		t.Fatal("пересказ достался двоим")
	}
	b.sql(`UPDATE game SET recap_claimed_at = now() - interval '31 minutes'`)
	if b.claim("recaps") != session {
		t.Fatal("помощник пропал, работа не вернулась")
	}
	b.give("recaps", session, `{"error":"модель упала"}`, 200)
	b.claim("recaps")
	b.give("recaps", session, `{"error":"модель упала"}`, 200)
	b.status(session, "ready")
}

func TestRebuildWritesANewRecapAndKeepsTheOldFile(t *testing.T) {
	b := newBench(t)
	b.start()
	session := uuid.NewString()
	b.say(SessionFinished, session)
	b.status(session, "recap")
	b.claim("recaps")
	b.give("recaps", session, `{"text":"Старый."}`, 200)
	b.status(session, "ready")
	b.call("transcript", "POST", "/games/"+session+"/report", nil, 200)
	b.status(session, "recap")
	b.call("transcript", "GET", "/games/"+session+"/report.pdf", nil, 200)
	b.claim("recaps")
	b.give("recaps", session, `{"text":"Новый."}`, 200)
	b.status(session, "ready")
	b.call("transcript", "POST", "/games/"+session+"/report?now=1", nil, 200)
	b.status(session, "ready")
	b.calm()
	if len(b.sources) != 3 || !strings.Contains(b.sources[1], "Новый.") || !strings.Contains(b.sources[2], "Новый.") {
		t.Fatalf("сборок %d, или не тот пересказ", len(b.sources))
	}
}

// ── Речь ────────────────────────────────────────────────────────────────────

func TestSpeechQueue(t *testing.T) {
	b := newBench(t)
	session := uuid.NewString()
	_, segments := b.record(session, "ready")
	status := func() string {
		return decode[map[string][]Run](t, b.call("transcript", "GET", "/runs?session="+session, nil, 200))[session][0].Status
	}
	for range 5 {
		if b.claim("segments") != segments[0] {
			t.Fatal("возврат не должен считаться попыткой")
		}
		b.give("segments", segments[0], `{"release":true}`, 200)
	}
	b.claim("segments")
	b.give("segments", segments[0], `{"error":"битый файл"}`, 200)
	if b.claim("segments") != segments[1] {
		t.Fatal("сначала остальные, потом неудачный")
	}
	// Помощник трижды пропал со вторым куском.
	for range 2 {
		b.sql(`UPDATE segment SET claimed_at = now() - interval '21 minutes' WHERE id = $1`, segments[1])
		for id := b.claim("segments"); id != segments[1]; id = b.claim("segments") {
			b.give("segments", id, `{"error":"битый файл"}`, 200)
		}
	}
	if status() != "transcribing" {
		t.Fatal(status())
	}
	b.sql(`UPDATE segment SET claimed_at = now() - interval '21 minutes' WHERE id = $1`, segments[1])
	for id := b.claim("segments"); id != ""; id = b.claim("segments") {
		b.give("segments", id, `{"error":"битый файл"}`, 200)
	}
	if status() != "ready" {
		t.Fatal("стол не ждёт безнадёжные куски, а он " + status())
	}
	var ready int
	_ = b.store.db.QueryRow(context.Background(), `SELECT count(*) FROM outbox WHERE body->>'event' = 'speech.ready'`).Scan(&ready)
	if ready != 1 {
		t.Fatalf("речь закончилась %d раз", ready)
	}
	for _, bad := range []string{`{}`, `{"phrases":[],"error":"x"}`, `{"text":"это не пересказ"}`, `{"phrases":[{"text":""}]}`, `криво`} {
		b.give("segments", segments[0], bad, 422)
	}
}

// ── Приём записи ────────────────────────────────────────────────────────────

func TestRecordingArrivesOnceHoweverOftenItIsSent(t *testing.T) {
	b := newBench(t)
	session, run := uuid.NewString(), uuid.NewString()
	person, ghost := uuid.NewString(), uuid.NewString()
	b.segment(run, person, []byte("OggS"), 0, 410) // о заходе ещё не слышали
	body := b.run(session, run, person, "live", 1)
	body["participants"] = append(body["participants"].([]map[string]string), map[string]string{"id": ghost, "jitsi_id": "ssrc-1"})
	body["music"] = []map[string]any{{"id": uuid.NewString(), "path": "a.mp3", "started_at": "2026-12-16T18:00:00Z", "ended_at": "2026-12-16T18:01:00Z"}}
	for range 2 {
		b.call("table", "PUT", "/runs/"+run, body, 200)
	}
	b.segment(run, uuid.NewString(), []byte("OggS"), 0, 409)
	voice := bytes.Repeat([]byte("звук"), 100_000)
	id := b.segment(run, person, voice, 0, 200)
	path := "/runs/" + run + "/segments/" + id + "?participant_id=" + person + "&started_at=2026-12-16T18:00:00Z&ended_at=2026-12-16T18:01:00Z"
	b.call("table", "PUT", path, voice, 200)

	// Безымянный голос больше не присылают. Ведущего тоже, но за ним уже есть запись.
	body = b.run(session, run, person, "ready", 1)
	body["participants"] = []map[string]string{}
	b.call("table", "PUT", "/runs/"+run, body, 200)
	got := decode[map[string][]Run](t, b.call("transcript", "GET", "/runs?session="+session, nil, 200))[session][0]
	if len(got.Participants) != 1 || len(got.Segments) != 1 || len(got.Music) != 1 || got.Segments[0].Bytes != int64(len(voice)) {
		t.Fatalf("%+v", got)
	}
	if got.Status != "stopping" {
		t.Fatalf("хвост ещё едет, а заход %s", got.Status)
	}
	if left, _ := filepath.Glob(filepath.Join(b.store.dir, "segments", "*.part")); len(left) > 0 {
		t.Fatalf("остались недописанные файлы: %v", left)
	}
	b.call("table", "PUT", "/runs/"+run+"/segments/"+id+"?participant_id=x", voice, 422)
	body["status"] = "выдумка"
	b.call("table", "PUT", "/runs/"+run, body, 422)
}

func TestInterruptedGameKeepsNoRecording(t *testing.T) {
	for _, event := range []string{SessionInterrupted, SessionDeleted} {
		b := newBench(t)
		b.start()
		session := uuid.NewString()
		run, segments := b.record(session, "live")
		b.say(event, session)
		b.until("записи стёрты", func() bool {
			return string(b.call("transcript", "GET", "/runs?session="+session, nil, 200)) == "{}\n"
		})
		for _, id := range segments {
			if _, err := os.Stat(b.store.segmentPath(id)); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("файл записи остался")
			}
		}
		b.call("table", "PUT", "/runs/"+run, b.run(session, run, uuid.NewString(), "ready", 0), 410)
		b.segment(run, uuid.NewString(), []byte("OggS"), 0, 410)
		b.call("transcript", "POST", "/games/"+session+"/report", nil, 410)
		b.stop()
	}
}

// Кусок приехал ровно в тот миг, когда игру стирали: файла остаться не должно.
func TestSegmentArrivingDuringEraseLeavesNoFile(t *testing.T) {
	b := newBench(t)
	for range 20 {
		session, run, person := uuid.NewString(), uuid.NewString(), uuid.NewString()
		b.call("table", "PUT", "/runs/"+run, b.run(session, run, person, "live", 1), 200)
		var both sync.WaitGroup
		both.Go(func() { _ = b.store.erase(context.Background(), session) })
		both.Go(func() {
			_, _ = b.store.PutSegment(context.Background(), run,
				Segment{ID: uuid.NewString(), ParticipantID: person, Started: time.Now(), Ended: time.Now()}, strings.NewReader("OggS"))
		})
		both.Wait()
	}
	if left, _ := os.ReadDir(filepath.Join(b.store.dir, "segments")); len(left) > 0 {
		t.Fatalf("осталось файлов: %d", len(left))
	}
}

func TestEveryServiceOpensOnlyItsOwnDoors(t *testing.T) {
	b := newBench(t)
	id := uuid.NewString()
	for path, scope := range map[string]string{
		"POST /helper/segments/claim": "ai-jobs", "GET /runs?session=" + id: "transcript", "POST /builds/" + id + "/sent": "reports",
		"GET /games/" + id + "/report": "transcript",
	} {
		method, path, _ := strings.Cut(path, " ")
		for _, stranger := range []string{"table", "ai-jobs", "transcript", "reports"} {
			want := 403
			if stranger == scope {
				want = 200
			}
			b.call(stranger, method, path, nil, want)
		}
		b.call("", method, path, nil, 401)
	}
	b.call("transcript", "GET", "/segments/..%2F..%2Fetc/audio", nil, 404)
}

// ── Перенос ─────────────────────────────────────────────────────────────────

func TestOldRecordsMoveOnce(t *testing.T) {
	b := newBench(t)
	media := t.TempDir()
	keep, gone := uuid.NewString(), uuid.NewString()
	run, erased, person, hero, done, work, lost := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString(),
		uuid.NewString(), uuid.NewString(), uuid.NewString()
	for _, name := range []string{"table/segments", "reports"} {
		_ = os.MkdirAll(filepath.Join(media, name), 0o755)
	}
	write := func(name, text string) { _ = os.WriteFile(filepath.Join(media, name), []byte(text), 0o644) }
	write("table/segments/"+done+".ogg", "OggS1")
	write("table/segments/"+work+".ogg", "OggS22")
	write("reports/"+keep+".pdf", "%PDF")
	write("theme.mp3", "музыка")
	b.sql(`CREATE TABLE public.game_session (id uuid, name text, created_at timestamptz);
		CREATE TABLE public.table_session (id uuid, game_session_id uuid, room_url text, status text, status_detail text,
			created_at timestamptz DEFAULT now(), joined_at timestamptz, left_at timestamptz);
		CREATE TABLE public.table_participant (id uuid, table_session_id uuid, jitsi_id text, display_name text, character_id uuid,
			bind_kind text, observer_code text);
		CREATE TABLE public.table_segment (id uuid, table_session_id uuid, participant_id uuid, file_path text,
			real_started_at timestamptz DEFAULT now(), real_ended_at timestamptz DEFAULT now(), status text, error text,
			claimed_at timestamptz, attempts int DEFAULT 0);
		CREATE TABLE public.table_utterance (id uuid DEFAULT gen_random_uuid(), table_session_id uuid, segment_id uuid, text text,
			confidence float, real_started_at timestamptz DEFAULT now(), real_ended_at timestamptz DEFAULT now());
		CREATE TABLE public.table_music_span (id uuid DEFAULT gen_random_uuid(), table_session_id uuid, path text,
			started_at timestamptz DEFAULT now(), ended_at timestamptz DEFAULT now(), position_start float DEFAULT 0, position_end float DEFAULT 1);
		CREATE TABLE public.game_report (game_session_id uuid, status text, file_path text, error text, recap text,
			recap_attempts int DEFAULT 0, skip_ai bool DEFAULT false, requested_at timestamptz DEFAULT now(), built_at timestamptz, sent_at timestamptz)`)
	t.Cleanup(func() {
		b.sql(`DROP TABLE public.game_session, public.table_session, public.table_participant, public.table_segment,
			public.table_utterance, public.table_music_span, public.game_report`)
	})
	b.sql(`INSERT INTO public.game_session VALUES ($1, 'Тьма: «начало»', '2026-12-16T22:00:00Z')`, keep)
	b.sql(`INSERT INTO public.table_session (id, game_session_id, room_url, status) VALUES ($1, $2, 'r', 'transcribing'), ($3, $4, 'r', 'discarded')`,
		run, keep, erased, gone)
	b.sql(`INSERT INTO public.table_participant VALUES ($1, $2, 'j', 'Аня', $3, 'character', NULL)`, person, run, hero)
	for id, status := range map[string]string{done: "ready", work: "transcribing", lost: "pending"} {
		b.sql(`INSERT INTO public.table_segment (id, table_session_id, participant_id, file_path, status) VALUES ($1, $2, $3, $4, $5)`,
			id, run, person, "table/segments/"+id+".ogg", status)
	}
	b.sql(`INSERT INTO public.table_utterance (table_session_id, segment_id, text) VALUES ($1, $2, 'Привет.')`, run, done)
	b.sql(`INSERT INTO public.table_music_span (table_session_id, path) VALUES ($1, 'theme.mp3')`, run)
	b.sql(`INSERT INTO public.game_report (game_session_id, status, file_path, recap) VALUES ($1, 'sent', $2, 'Было.')`, keep, "reports/"+keep+".pdf")

	for range 2 {
		if err := b.store.Import(context.Background(), media, b.builder.Log); err != nil {
			t.Fatal(err)
		}
	}
	got := decode[map[string][]Run](t, b.call("transcript", "GET", "/runs?session="+keep+"&session="+gone, nil, 200))
	if len(got) != 1 || len(got[keep]) != 1 {
		t.Fatalf("%+v", got)
	}
	r := got[keep][0]
	if r.Status != "transcribing" || len(r.Segments) != 3 || len(r.Utterances) != 1 || len(r.Music) != 1 ||
		r.Participants[0].Bind != "character:"+hero {
		t.Fatalf("%+v", r)
	}
	for _, g := range r.Segments {
		want := map[string]Segment{done: {Status: "ready", Bytes: 5}, work: {Status: "transcribing", Bytes: 6}, lost: {Status: "error"}}[g.ID]
		if g.Status != want.Status || g.Bytes != want.Bytes {
			t.Fatalf("%+v, ждали %+v", g, want)
		}
	}
	if got := b.report(keep); got.Status != "sent" || got.FileName != "Тьма начало 17.12.2026.pdf" {
		t.Fatalf("%+v", got)
	}
	b.call("transcript", "GET", "/games/"+keep+"/report.pdf", nil, 200)
	b.call("table", "PUT", "/runs/"+erased, b.run(gone, erased, person, "ready", 0), 410)
	if left, _ := filepath.Glob(filepath.Join(media, "*", "*", "*.ogg")); len(left) > 0 {
		t.Fatalf("записи остались в открытой папке: %v", left)
	}
	if _, err := os.Stat(filepath.Join(media, "theme.mp3")); err != nil {
		t.Fatal("чужой файл пропал")
	}
}
