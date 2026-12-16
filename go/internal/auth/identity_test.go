package auth

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestAuthKeepsTokenUntilItExpires(t *testing.T) {
	asked, life := 0, 3600
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, secret, _ := r.BasicAuth()
		if id != "table-bridge" || secret != "s" || r.FormValue("grant_type") != "client_credentials" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		asked++
		fmt.Fprintf(w, `{"access_token":"t%d","expires_in":%d}`, asked, life)
	}))
	defer server.Close()
	sign := func(a *Identity) (string, error) {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		err := a.Sign(req)
		return req.Header.Get("Authorization"), err
	}

	me := &Identity{URL: server.URL, ID: "table-bridge", Secret: "s"}
	for range 3 {
		if got, err := sign(me); err != nil || got != "Bearer t1" {
			t.Fatalf("want the first token, got %q, %v", got, err)
		}
	}
	life = 30 // короче запаса: такой токен сразу пора менять
	short := &Identity{URL: server.URL, ID: "table-bridge", Secret: "s"}
	_, _ = sign(short)
	if got, _ := sign(short); got != "Bearer t3" {
		t.Fatalf("expired token was reused: %q", got)
	}
	if _, err := sign(&Identity{URL: server.URL, ID: "table-bridge", Secret: "wrong"}); err == nil {
		t.Fatal("a refused secret must be an error")
	}
}
