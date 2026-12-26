package core

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func testIncidents() *Incidents {
	inc := &Incidents{Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	inc.Start()
	return inc
}

func takeIncident(t *testing.T, inc *Incidents) (Incident, bool) {
	t.Helper()
	select {
	case i := <-inc.queue:
		return i, true
	default:
		return Incident{}, false
	}
}

func TestLogHandlerRecordsGapsAndErrorsOnly(t *testing.T) {
	inc := testIncidents()
	var out bytes.Buffer
	log := slog.New(inc.LogHandler(slog.NewTextHandler(&out, nil)))
	session, user := uuid.New(), uuid.New()

	log.Info("просто так", "session", session)
	log.Warn("стол занят", "session", session)
	if _, ok := takeIncident(t, inc); ok {
		t.Fatal("INFO и обычный WARN — не происшествия")
	}

	log.Warn("нет у Go: действие", "session", session.String(), "user", user, "msg_type", "dance",
		incidentRaw([]byte(`{"msg_type":"dance","steps":3}`)))
	i, ok := takeIncident(t, inc)
	if !ok || i.Kind != "gap" || i.Session == nil || *i.Session != session || i.User == nil || *i.User != user {
		t.Fatalf("нет у Go: %+v", i)
	}
	if raw, _ := i.Request.(json.RawMessage); string(raw) != `{"msg_type":"dance","steps":3}` {
		t.Fatalf("сообщение как есть: %#v", i.Request)
	}
	if i.Detail["msg_type"] != "dance" {
		t.Fatalf("тип сообщения в отпечаток: %+v", i.Detail)
	}
	if strings.Contains(out.String(), "steps") || strings.Contains(out.String(), "incident.raw") {
		t.Fatalf("сообщение сокета в текст журнала не идёт: %s", out.String())
	}
	if !strings.Contains(out.String(), "msg_type=dance") {
		t.Fatalf("остальное в журнале как было: %s", out.String())
	}

	log.Error("не записалось", "err", io.ErrUnexpectedEOF, "path", "/session/"+session.String()+"/objects")
	i, ok = takeIncident(t, inc)
	if !ok || i.Kind != "error" || i.Detail["err"] != io.ErrUnexpectedEOF.Error() || i.Path != "/session/{id}/objects" {
		t.Fatalf("ошибка: путь без id, чтобы разные игры сливались: %+v", i)
	}

	other := Incident{Kind: "gap", Message: "нет у Go: действие", Detail: map[string]any{"msg_type": "sing"}}
	same := Incident{Kind: "gap", Message: "нет у Go: действие", Detail: map[string]any{"msg_type": "dance"}}
	if other.fingerprint() == same.fingerprint() || same.fingerprint() != (Incident{Kind: "gap",
		Message: "нет у Go: действие", Detail: map[string]any{"msg_type": "dance", "why": "иное"}}).fingerprint() {
		t.Fatal("отпечаток: тип сообщения различает, прочие подробности — нет")
	}
}

func TestMiddlewarePanicAnd5xx(t *testing.T) {
	inc := testIncidents()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /session/{session_id}/boom", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		noteWho(r, uuid.MustParse("11111111-1111-1111-1111-111111111111"))
		panic("сломалось")
	})
	mux.HandleFunc("POST /bad", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		fail(w, http.StatusInternalServerError, "Данные записаны не так")
	})
	mux.HandleFunc("GET /busy", func(w http.ResponseWriter, r *http.Request) {
		fail(w, http.StatusServiceUnavailable, "повторите")
	})
	mux.HandleFunc("POST /auth/login", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		fail(w, http.StatusBadGateway, "auth лежит")
	})
	h := inc.Middleware(mux)

	sid := uuid.New()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("POST", "/session/"+sid.String()+"/boom", strings.NewReader(`{"hp":3,"api_token":"x"}`)))
	if w.Code != 500 || !strings.Contains(w.Body.String(), "Internal Server Error") {
		t.Fatalf("паника — 500: %d %s", w.Code, w.Body)
	}
	i, ok := takeIncident(t, inc)
	if !ok || i.Kind != "panic" || i.Message != "сломалось" || !strings.Contains(i.Stack, "incidents_test.go") {
		t.Fatalf("паника: %+v", i)
	}
	if i.Path != "POST /session/{session_id}/boom" || i.Session == nil || *i.Session != sid || i.User == nil {
		t.Fatalf("паника: ручка, сессия и кто: %+v", i)
	}
	body := i.Request.(map[string]any)["body"].(map[string]any)
	if body["hp"] != float64(3) || body["api_token"] != "***" {
		t.Fatalf("тело запроса без секретов: %+v", body)
	}

	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("POST", "/bad", strings.NewReader(`[1,2]`)))
	i, ok = takeIncident(t, inc)
	if !ok || i.Kind != "http" || i.Status != 500 || !strings.Contains(i.Message, "Данные записаны не так") {
		t.Fatalf("500: %+v", i)
	}

	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/busy", nil))
	if _, ok := takeIncident(t, inc); ok || w.Code != 503 {
		t.Fatal("503 — не происшествие")
	}

	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("POST", "/auth/login", strings.NewReader(`{"email":"a","password":"b"}`)))
	i, ok = takeIncident(t, inc)
	if !ok || i.Request.(map[string]any)["body"] != "скрыто: вход и токены" {
		t.Fatalf("тело входа не хранится: %+v", i)
	}
}

func TestRecordDropsWhenFull(t *testing.T) {
	inc := testIncidents()
	for n := 0; n < incidentQueue+5; n++ {
		inc.Record(Incident{Kind: "error"})
	}
	if inc.dropped.Load() != 5 {
		t.Fatalf("потеряно %d", inc.dropped.Load())
	}
	var none *Incidents
	none.Record(Incident{}) // ядро без журнала происшествий
}
