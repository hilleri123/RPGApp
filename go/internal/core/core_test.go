package core

import (
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func front(t *testing.T) *httptest.Server {
	t.Helper()
	s := &Server{Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	return srv
}

func TestHandlerAnswersWithAndWithoutApi(t *testing.T) {
	srv := front(t)
	for _, path := range []string{"/api/auth/me", "/auth/me"} {
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized || !strings.Contains(string(body), `"detail":"Не авторизован"`) {
			t.Fatalf("%s: %d %s", path, resp.StatusCode, body)
		}
	}
}

// Незнакомый путь и знакомый путь другим методом — 404, как FastAPI отвечал на незнакомый путь.
func TestUnknownRouteIsNotFound(t *testing.T) {
	srv := front(t)
	for _, c := range []struct{ method, path string }{
		{http.MethodGet, "/api/scenarios/full/00000000-0000-0000-0000-000000000000"},
		{http.MethodPost, "/api/auth/me"},
		{http.MethodGet, "/.env"},
	} {
		req, _ := http.NewRequest(c.method, srv.URL+c.path, nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound || strings.TrimSpace(string(body)) != `{"detail":"Not Found"}` {
			t.Fatalf("%s %s: %d %s", c.method, c.path, resp.StatusCode, body)
		}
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
