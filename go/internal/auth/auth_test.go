package auth

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

const botToken = "123:test"

func initData(t *testing.T, token string, at time.Time, user string) string {
	t.Helper()
	values := url.Values{"auth_date": {fmt.Sprint(at.Unix())}, "user": {user}, "signature": {"x"}}
	var lines []string
	for key := range values {
		lines = append(lines, key+"="+values.Get(key))
	}
	sort.Strings(lines)
	values.Set("hash", hex.EncodeToString(digest(digest([]byte("WebAppData"), token), strings.Join(lines, "\n"))))
	return values.Encode()
}

func TestTelegramSignature(t *testing.T) {
	now := time.Now()
	good := initData(t, botToken, now, `{"id":7,"first_name":"Аня","username":"anya"}`)
	if p, err := verifyInitData(good, botToken, now); err != nil || p.ID != 7 || p.Username != "anya" {
		t.Fatalf("правильные данные не приняты: %+v %v", p, err)
	}
	for what, bad := range map[string]string{
		"чужой бот":            initData(t, "999:other", now, `{"id":7}`),
		"старые данные":        initData(t, botToken, now.Add(-time.Hour), `{"id":7}`),
		"подменён человек":     strings.Replace(good, "%22id%22%3A7", "%22id%22%3A8", 1),
		"нет подписи":          "auth_date=1&user=%7B%7D",
		"нет пользователя":     initData(t, botToken, now, `{}`),
		"нечего разбирать":     "%zz",
		"пустая подпись":       "hash=&auth_date=1",
		"подписано без токена": initData(t, "", now, `{"id":7}`),
	} {
		if _, err := verifyInitData(bad, botToken, now); err == nil {
			t.Errorf("принято: %s", what)
		}
	}
	if _, err := verifyInitData(initData(t, "", now, `{"id":7}`), "", now); err == nil {
		t.Error("без токена бота вход через Telegram открыт всем")
	}
}

func TestKeyIsKeptBetweenStarts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keys", "auth.pem")
	first, err := LoadSigner(path)
	if err != nil {
		t.Fatal(err)
	}
	second, err := LoadSigner(path)
	if err != nil || first.id != second.id {
		t.Fatalf("ключ сменился: %v", err)
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != 0o600 {
		t.Errorf("ключ читают посторонние: %v", info.Mode())
	}
}

// ── сервис целиком, с настоящим Postgres ─────────────────────────────────────

type bench struct {
	t      *testing.T
	server *Server
	http   *httptest.Server
	core   string
}

// newBench требует базу в AUTH_TEST_DSN; всё создаётся в отдельной схеме и удаляется.
func newBench(t *testing.T) *bench {
	t.Helper()
	dsn := os.Getenv("AUTH_TEST_DSN")
	if dsn == "" {
		t.Skip("нет AUTH_TEST_DSN")
	}
	store, err := OpenStore(context.Background(), dsn, "auth_gotest")
	if err != nil {
		t.Fatal(err)
	}
	signer, err := LoadSigner(filepath.Join(t.TempDir(), "auth.pem"))
	if err != nil {
		t.Fatal(err)
	}
	server := &Server{
		Store: store, Signer: signer, BotToken: botToken, Now: time.Now,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Clients: map[string]Client{
			"core": {Secret: "s1", Scopes: []string{"accounts"}},
			"bot":  {Secret: "s2", Scopes: []string{"links", "lobbies"}},
			"off":  {Secret: "", Scopes: []string{"accounts"}},
		},
	}
	b := &bench{t: t, server: server, http: httptest.NewServer(server.Handler())}
	t.Cleanup(func() {
		b.http.Close()
		_, _ = store.db.Exec(context.Background(), "DROP SCHEMA auth_gotest CASCADE")
		store.Close()
	})
	b.core = b.token("core", "s1")
	return b
}

func (b *bench) token(client, secret string) string {
	b.t.Helper()
	request, _ := http.NewRequest("POST", b.http.URL+"/oauth/token", strings.NewReader("grant_type=client_credentials"))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.SetBasicAuth(client, secret)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		b.t.Fatal(err)
	}
	defer response.Body.Close()
	var out struct {
		AccessToken string `json:"access_token"`
	}
	_ = json.NewDecoder(response.Body).Decode(&out)
	return out.AccessToken
}

func (b *bench) call(want int, method, path, token string, body any) map[string]any {
	b.t.Helper()
	raw, _ := json.Marshal(body)
	request, _ := http.NewRequest(method, b.http.URL+path, bytes.NewReader(raw))
	request.Header.Set("Authorization", "Bearer "+token)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		b.t.Fatal(err)
	}
	defer response.Body.Close()
	out := map[string]any{}
	_ = json.NewDecoder(response.Body).Decode(&out)
	if response.StatusCode != want {
		b.t.Fatalf("%s %s %s: %d вместо %d: %v", method, path, raw, response.StatusCode, want, out)
	}
	return out
}

type m = map[string]any

func account(in map[string]any) m { return in["account"].(map[string]any) }

func TestServicesGetOnlyTheirRights(t *testing.T) {
	b := newBench(t)
	if b.token("core", "wrong") != "" || b.token("nobody", "") != "" || b.token("off", "") != "" {
		t.Fatal("токен выдан без секрета")
	}
	bot := b.token("bot", "s2")
	b.call(403, "POST", "/sessions", bot, m{"name": "x"})
	b.call(403, "POST", "/links", b.core, m{"id": 1})
	b.call(401, "POST", "/sessions", "", m{})

	b.call(200, "POST", "/accounts", b.core, m{"name": "Бран", "password": "пароль"})
	person := b.call(200, "POST", "/sessions", b.core, m{"name": "Бран", "password": "пароль"})
	b.call(401, "POST", "/sessions", person["access_token"].(string), m{"name": "Бран"}) // человек — не сервис
}

func TestPasswordLogin(t *testing.T) {
	b := newBench(t)
	made := b.call(200, "POST", "/accounts", b.core, m{"name": "Бран", "email": "a@b.c", "password": "один"})
	b.call(409, "POST", "/accounts", b.core, m{"name": "Бран", "password": "x"})
	b.call(409, "POST", "/accounts", b.core, m{"name": "Другой", "email": "a@b.c", "password": "x"})
	b.call(422, "POST", "/accounts", b.core, m{"name": "Длинный", "password": strings.Repeat("я", 40)})
	b.call(422, "POST", "/accounts", b.core, m{"name": " ", "password": "x"})

	wrong := b.call(401, "POST", "/sessions", b.core, m{"name": "Бран", "password": "два"})
	nobody := b.call(401, "POST", "/sessions", b.core, m{"name": "Никто", "password": "два"})
	if wrong["detail"] != nobody["detail"] {
		t.Error("по ответу видно, есть ли такое имя")
	}
	in := b.call(200, "POST", "/sessions", b.core, m{"name": "Бран", "password": "один"})
	if account(in)["id"] != made["id"] {
		t.Error("вошёл кто-то другой")
	}
}

func TestSessionsEnd(t *testing.T) {
	b := newBench(t)
	id := b.call(200, "POST", "/accounts", b.core, m{"name": "Бран", "password": "один"})["id"].(string)
	login := func() string {
		return b.call(200, "POST", "/sessions", b.core, m{"name": "Бран", "password": "один"})["refresh_token"].(string)
	}
	here, there, gone := login(), login(), login()

	more := b.call(200, "POST", "/sessions/continue", b.core, m{"refresh_token": here})
	if more["refresh_token"] != here {
		t.Error("токен сменился: другие вкладки выкинуло бы")
	}
	b.call(200, "POST", "/sessions/end", b.core, m{"refresh_token": gone})
	b.call(401, "POST", "/sessions/continue", b.core, m{"refresh_token": gone})

	path := "/accounts/" + id
	b.call(401, "PATCH", path, b.core, m{"password": "два"})
	b.call(401, "PATCH", path, b.core, m{"password": "два", "old_password": "нет"})
	b.call(200, "PATCH", path, b.core, m{"password": "два", "old_password": "один", "keep_refresh": here})
	b.call(200, "POST", "/sessions/continue", b.core, m{"refresh_token": here})
	b.call(401, "POST", "/sessions/continue", b.core, m{"refresh_token": there})
	b.call(401, "POST", "/sessions", b.core, m{"name": "Бран", "password": "один"})

	b.call(200, "PATCH", path, b.core, m{"password": "три", "reset": true})
	b.call(401, "POST", "/sessions/continue", b.core, m{"refresh_token": here})
	b.call(200, "POST", "/sessions", b.core, m{"account_id": id})

	a := b.call(200, "PATCH", path, b.core, m{"name": "Бран", "email": "a@b.c", "telegram_id": 5})
	if a["email"] != "a@b.c" || a["telegram_id"] != 5.0 {
		t.Errorf("правка не записана: %v", a)
	}
	if a = b.call(200, "PATCH", path, b.core, m{"email": nil}); a["email"] != nil || a["telegram_id"] != 5.0 {
		t.Errorf("очищено не то: %v", a)
	}
	b.call(404, "PATCH", "/accounts/nope", b.core, m{"name": "x"})
}

func TestLinkWorksOnce(t *testing.T) {
	b := newBench(t)
	bot := b.token("bot", "s2")
	link := b.call(200, "POST", "/links", bot, m{"id": 7, "first_name": "Аня", "username": "Anya"})["token"]
	var wins, losses int
	var mu sync.Mutex
	var wait sync.WaitGroup
	for range 8 {
		wait.Add(1)
		go func() {
			defer wait.Done()
			raw, _ := json.Marshal(m{"link": link})
			request, _ := http.NewRequest("POST", b.http.URL+"/sessions", bytes.NewReader(raw))
			request.Header.Set("Authorization", "Bearer "+b.core)
			response, err := http.DefaultClient.Do(request)
			if err != nil {
				return
			}
			response.Body.Close()
			mu.Lock()
			defer mu.Unlock()
			if response.StatusCode == 200 {
				wins++
			} else {
				losses++
			}
		}()
	}
	wait.Wait()
	if wins != 1 || losses != 7 {
		t.Fatalf("по одной ссылке вошли %d раз", wins)
	}
}

func TestTelegramFindsAndLinksAccounts(t *testing.T) {
	b := newBench(t)
	enter := func(id int, name, username string) m {
		user := fmt.Sprintf(`{"id":%d,"first_name":%q,"username":%q}`, id, name, username)
		return b.call(200, "POST", "/sessions", b.core, m{"init_data": initData(t, botToken, time.Now(), user)})
	}
	// Из ядра: один с паролем и известным @username, второй заведён мастером без привязки.
	known, invited := "11111111-1111-1111-1111-111111111111", "22222222-2222-2222-2222-222222222222"
	people := m{"accounts": []m{
		{"id": known, "name": "Логин", "username": "Anya", "password_hash": "$2b$12$abcdefghijklmnopqrstuv"},
		{"id": invited, "name": "Заготовка", "username": "boris"},
	}}
	if got := b.call(200, "POST", "/accounts/import", b.core, people); got["added"] != 2.0 {
		t.Fatalf("перенесены не все: %v", got)
	}
	if got := b.call(200, "POST", "/accounts/import", b.core, people); got["added"] != 0.0 || got["skipped"] != 0.0 {
		t.Fatalf("повторный перенос что-то сделал: %v", got)
	}

	if a := account(enter(1, "Анна", "anya")); a["id"] != known || a["name"] != "Логин" {
		t.Errorf("имя для входа с паролем сменилось: %v", a)
	}
	if a := account(enter(2, "Борис", "Boris")); a["id"] != invited || a["name"] != "Борис" {
		t.Errorf("приглашённый не узнан: %v", a)
	}
	fresh := enter(3, "Вера", "vera")
	if fresh["created"] != true || account(enter(3, "Вера", "vera"))["id"] != account(fresh)["id"] {
		t.Error("один человек завёл две записи")
	}
	// @username перешёл другому: прежний владелец его теряет, но остаётся собой.
	if a := account(enter(4, "Глеб", "vera")); a["id"] == account(fresh)["id"] {
		t.Error("по чужому @username вошли в чужую запись")
	}
	if a := account(enter(3, "Вера", "")); a["id"] != account(fresh)["id"] || a["username"] != nil {
		t.Errorf("прежний владелец: %v", a)
	}
}

func TestPythonHashesStillWork(t *testing.T) {
	b := newBench(t)
	// bcrypt.hashpw(b"secret", ...) из Python
	hash := os.Getenv("AUTH_TEST_PY_HASH")
	if hash == "" {
		t.Skip("нет AUTH_TEST_PY_HASH")
	}
	b.call(200, "POST", "/accounts/import", b.core, m{"accounts": []m{
		{"id": "33333333-3333-3333-3333-333333333333", "name": "Старый", "password_hash": hash}}})
	b.call(200, "POST", "/sessions", b.core, m{"name": "Старый", "password": "secret"})
}

func TestTicketOpensOneRoomAndNothingElse(t *testing.T) {
	signer, err := LoadSigner(filepath.Join(t.TempDir(), "auth.pem"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	server := &Server{Signer: signer, Now: func() time.Time { return now }, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Clients: map[string]Client{"core": {Secret: "s", Scopes: []string{"accounts"}}}}
	site := httptest.NewServer(server.Handler())
	defer site.Close()
	ask := func(path, token, body string) map[string]any {
		req, _ := http.NewRequest("POST", site.URL+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		} else {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			req.SetBasicAuth("core", "s")
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		out := map[string]any{"status": resp.StatusCode}
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return out
	}
	core := ask("/oauth/token", "", "grant_type=client_credentials")["access_token"].(string)
	body := `{"account_id":"00000000-0000-4000-8000-000000000001","room":"session:1","keep":true}`
	ticket := ask("/tickets", core, body)["token"].(string)

	keys := &Verifier{URL: site.URL + "/.well-known/jwks.json", HTTP: http.DefaultClient}
	claims, err := keys.Ticket(context.Background(), ticket)
	if err != nil || claims.Room != "session:1" || !claims.Keep {
		t.Fatalf("%+v %v", claims, err)
	}
	if _, err := keys.Ticket(context.Background(), core); err == nil {
		t.Error("токен сервиса сошёл за пропуск")
	}
	if got := ask("/tickets", ticket, body)["status"]; got != http.StatusUnauthorized {
		t.Errorf("с пропуском пустили в auth: %v", got)
	}
	site.Close() // ключ уже известен
	if _, err := keys.Ticket(context.Background(), ticket); err != nil {
		t.Error(err)
	}
	now = now.Add(-time.Hour)
	old, _ := signer.sign(Claims{Kind: "table", Room: "session:1"}, time.Minute, now)
	if _, err := keys.Ticket(context.Background(), old); err == nil {
		t.Error("просроченный пропуск принят")
	}
}
