package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// Ошибка ручки и её ответ 500 — одно происшествие, причина внутри него.
func TestFailureAndItsAnswerAreOneIncident(t *testing.T) {
	inc := testIncidents()
	s := &Server{Log: slog.New(inc.LogHandler(slog.NewTextHandler(io.Discard, nil)))}
	h := inc.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.answer(w, r, nil, errors.New("база упала"))
	}))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/x?token=abc&page=2", nil))
	i, ok := takeIncident(t, inc)
	if !ok || i.Kind != "http" || i.Status != 500 || i.Detail["err"] != "база упала" || i.Detail["cause"] != "ручка упала" {
		t.Fatalf("происшествие: %+v", i)
	}
	if q := i.Request.(map[string]any)["query"]; q != "page=2&token=%2A%2A%2A" {
		t.Fatalf("токен из адреса: %v", q)
	}
	if extra, ok := takeIncident(t, inc); ok {
		t.Fatalf("второе происшествие: %+v", extra)
	}
}

// Ошибка в журнале при успешном ответе никуда не девается, как и запись после ответа.
func TestLoggedErrorSurvivesGoodAnswer(t *testing.T) {
	inc := testIncidents()
	log := slog.New(inc.LogHandler(slog.NewTextHandler(io.Discard, nil)))
	var later context.Context
	h := inc.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.ErrorContext(r.Context(), "журнал хода")
		later = r.Context()
		w.WriteHeader(http.StatusOK)
	}))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", "/x", nil))
	if i, ok := takeIncident(t, inc); !ok || i.Kind != "error" || i.Message != "журнал хода" {
		t.Fatalf("ошибка при ответе 200: %+v", i)
	}
	log.ErrorContext(later, "в фоне")
	if i, ok := takeIncident(t, inc); !ok || i.Message != "в фоне" {
		t.Fatalf("ошибка после ответа: %+v", i)
	}
}

func TestIncidentJSONFitsPostgres(t *testing.T) {
	got := string(incidentJSON(json.RawMessage(`{"a\u0000b":"x\u0000y","n":12345678901234567890,"s":"\ud800"}`)))
	if got != "{\"ab\":\"xy\",\"n\":12345678901234567890,\"s\":\"\uFFFD\"}" {
		t.Fatal(got)
	}
	if got := string(incidentJSON(json.RawMessage("не json\x00"))); got != `{"unmarshalable":"не json"}` {
		t.Fatal(got)
	}
}

func TestBrokenBodyWithSecretIsHidden(t *testing.T) {
	inc := testIncidents()
	h := inc.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", "/users", strings.NewReader(`{"password":"qwerty"`)))
	i, _ := takeIncident(t, inc)
	if body, _ := i.Request.(map[string]any)["body"].(string); strings.Contains(body, "qwerty") || !strings.Contains(body, "скрыто") {
		t.Fatalf("тело: %v", i.Request)
	}
}

// Одна строка происшествия живёт не дольше 6 часов и не переходит через сводку в 9:00.
func TestIncidentMergeWindow(t *testing.T) {
	at := func(day, hour int) time.Time { return time.Date(2026, 12, day, hour, 0, 0, 0, moscow) }
	for _, c := range []struct{ now, since time.Time }{
		{at(27, 20), at(27, 14)},
		{at(27, 11), at(27, 9)},
		{at(27, 9), at(27, 9)},
		{at(27, 8), at(27, 2)},
	} {
		if got := mergeSince(c.now); !got.Equal(c.since) {
			t.Fatalf("%s: %s, ждали %s", c.now, got.In(moscow), c.since)
		}
	}
}

// Брокер не взял сообщение — отправитель тревоги это узнаёт.
func TestDeliverReportsDeadBroker(t *testing.T) {
	bot := &Bot{URL: "amqp://127.0.0.1:1/", Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	if bot.Deliver(map[string]any{"event": "admin_message"}) == nil {
		t.Fatal("мёртвый брокер принял сообщение")
	}
	if (&Bot{}).Deliver(1) == nil || (*Bot)(nil).Deliver(1) == nil {
		t.Fatal("без брокера доставки нет")
	}
}

// Большой файл формы лежит на диске, а не в памяти ядра.
func TestBigUploadStaysOutOfMemory(t *testing.T) {
	var buf bytes.Buffer
	form := multipart.NewWriter(&buf)
	part, _ := form.CreateFormFile("file", "big.mp3")
	_, _ = part.Write(make([]byte, 20<<20))
	form.Close()
	r := httptest.NewRequest("POST", "/audio", &buf)
	r.Header.Set("Content-Type", form.FormDataContentType())
	if err := r.ParseMultipartForm(maxUpload); err != nil {
		t.Fatal(err)
	}
	defer r.MultipartForm.RemoveAll()
	f, err := r.MultipartForm.File["file"][0].Open()
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, onDisk := f.(interface{ Fd() uintptr }); !onDisk {
		t.Fatalf("файл в памяти: %T", f)
	}
}

func TestSafeMediaHeaders(t *testing.T) {
	for name, want := range map[string]string{"a.png": "", "a.mp3": "", "a.m4a": "", "a.pdf": "", "a.svg": "",
		"a.html": "attachment", "a.xhtml": "attachment", "a.js": "attachment", "noext": "attachment"} {
		h := http.Header{}
		safeMediaHeaders(h, name)
		if h.Get("Content-Disposition") != want || h.Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("%s: %v", name, h)
		}
		if (name == "a.svg") != (h.Get("Content-Security-Policy") != "") {
			t.Fatalf("%s: песочница %v", name, h)
		}
	}
}

func TestContactsOnlyOf(t *testing.T) {
	me, other := uuid.New(), uuid.New()
	raw := `{"master":{"id":"` + other.String() + `","full_name":"М","email":"m@x","telegram_id":1},` +
		`"users":[{"id":"` + me.String() + `","full_name":"Я","email":"me@x","telegram_id":2}],` +
		`"characters":[{"id":"c","data":{"email":"почта героя"}}]}`
	got := string(contactsOnlyOf(json.RawMessage(raw), me))
	if strings.Contains(got, "m@x") || strings.Contains(got, `"telegram_id":1`) ||
		!strings.Contains(got, "me@x") || !strings.Contains(got, "почта героя") {
		t.Fatal(got)
	}
}
