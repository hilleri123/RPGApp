package core

import (
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/gorilla/websocket"
)

// python — ядро на Python для тестов: отвечает путём и адресом, а на /ws — эхом.
func python(t *testing.T) *url.URL {
	t.Helper()
	upgrade := websocket.Upgrader{}
	py := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/ws" {
			conn, err := upgrade.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close()
			kind, msg, err := conn.ReadMessage()
			if err == nil {
				_ = conn.WriteMessage(kind, append([]byte("эхо: "), msg...))
			}
			return
		}
		w.Header().Set("X-Host", r.Host)
		w.Header().Set("X-Forwarded-For-Seen", r.Header.Get("X-Forwarded-For"))
		_, _ = io.WriteString(w, "python "+r.Method+" "+r.URL.RequestURI())
	}))
	t.Cleanup(py.Close)
	target, _ := url.Parse(py.URL)
	return target
}

func front(t *testing.T) *httptest.Server {
	t.Helper()
	s := &Server{Python: python(t), Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	return srv
}

func TestWhatHasNotMovedGoesToPythonAsIs(t *testing.T) {
	srv := front(t)
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/lobby/1/players?x=1", strings.NewReader("{}"))
	req.Host = "testapp.example"
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "python POST /api/lobby/1/players?x=1" {
		t.Fatalf("Python получил не то: %q", body)
	}
	if resp.Header.Get("X-Host") != "testapp.example" {
		t.Fatalf("адрес сайта потерялся: %q", resp.Header.Get("X-Host"))
	}
	if resp.Header.Get("X-Forwarded-For-Seen") == "" {
		t.Fatal("Python не узнал, откуда пришёл запрос")
	}
}

func TestMovedHandlerAnswersWithAndWithoutApi(t *testing.T) {
	srv := front(t)
	for _, path := range []string{"/api/auth/me", "/auth/me"} {
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized || !strings.Contains(string(body), `"detail":"Не авторизован"`) {
			t.Fatalf("%s: ответил не Go: %d %s", path, resp.StatusCode, body)
		}
	}
	// Тот же путь другим методом в Go не заведён — его разбирает Python.
	resp, err := http.Post(srv.URL+"/api/auth/me", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != "python POST /api/auth/me" {
		t.Fatalf("POST должен уйти в Python: %q", body)
	}
}

func TestSocketGoesThroughToPython(t *testing.T) {
	srv := front(t)
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http")+"/api/ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.WriteMessage(websocket.TextMessage, []byte("привет")); err != nil {
		t.Fatal(err)
	}
	_, msg, err := conn.ReadMessage()
	if err != nil || string(msg) != "эхо: привет" {
		t.Fatalf("сокет не дошёл: %q %v", msg, err)
	}
}

func TestPythonDownIsBadGateway(t *testing.T) {
	dead, _ := url.Parse("http://127.0.0.1:1")
	s := &Server{Python: dead, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/scenarios/00000000-0000-0000-0000-000000000000/export/pdf", nil))
	if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "detail") {
		t.Fatalf("ждали 502 с detail: %d %s", rec.Code, rec.Body)
	}
}

func TestCookiesOverHTTPSAreCrossSiteAndPartitioned(t *testing.T) {
	rec := httptest.NewRecorder()
	(&Server{CookieSecure: true}).setCookies(rec, session{AccessToken: "a", RefreshToken: "r"})
	got := rec.Header().Values("Set-Cookie")
	if len(got) != 4 {
		t.Fatalf("ждали снять старую куку и поставить новую, по две на имя: %q", got)
	}
	for i, name := range []string{"access_token", "refresh_token"} {
		gone, set := got[2*i], got[2*i+1]
		if !strings.HasPrefix(gone, name+"=;") || !strings.Contains(gone, "Max-Age=0") || !strings.Contains(gone, "SameSite=Lax") {
			t.Fatalf("старая кука не снята: %q", gone)
		}
		for _, flag := range []string{"HttpOnly", "Secure", "SameSite=None", "Partitioned", "Path=/"} {
			if !strings.HasPrefix(set, name+"=") || !strings.Contains(set, flag) {
				t.Fatalf("у %s нет %s: %q", name, flag, set)
			}
		}
	}
}

func TestBareSiteAddressGetsSlashLikePython(t *testing.T) {
	for in, want := range map[string]string{
		"https://example.com":         "https://example.com/",
		"https://example.com/a/b.png": "https://example.com/a/b.png",
		"/media/a.png":                "/media/a.png",
	} {
		if got := *httpURL(&in); got != want {
			t.Fatalf("%s → %s, ждали %s", in, got, want)
		}
	}
}

func TestFailureIs(t *testing.T) {
	if !errors.Is(failure{status: 403, detail: "Нет доступа"}, noAccess) {
		t.Fatal("failure не узнаёт себя в errors.Is")
	}
	if errors.Is(scenarioNotFound, noAccess) {
		t.Fatal("разные failure совпали")
	}
}

// Пересекающиеся шаблоны ServeMux роняют ядро при старте — пусть их ловит тест.
func TestRoutesRegister(t *testing.T) {
	(&Server{}).routes(http.NewServeMux())
}
