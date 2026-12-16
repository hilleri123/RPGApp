package auth

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Identity меняет имя и секрет сервиса на короткий токен и держит его до конца срока.
type Identity struct {
	URL, ID, Secret string

	mu    sync.Mutex
	token string
	until time.Time
}

// Sign добавляет токен к запросу.
func (a *Identity) Sign(req *http.Request) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if time.Now().After(a.until) {
		if err := a.refresh(); err != nil {
			return err
		}
	}
	req.Header.Set("Authorization", "Bearer "+a.token)
	return nil
}

// Drop забывает токен: его не приняли.
func (a *Identity) Drop() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.until = time.Time{}
}

func (a *Identity) refresh() error {
	form := url.Values{"grant_type": {"client_credentials"}}
	req, err := http.NewRequest(http.MethodPost, a.URL, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth(a.ID, a.Secret)
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		return fmt.Errorf("токен сервиса: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("токен сервиса: %s", resp.Status)
	}
	var body struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return fmt.Errorf("токен сервиса: %w", err)
	}
	// Минута запаса: токен не должен закончиться в пути.
	a.token, a.until = body.AccessToken, time.Now().Add(time.Duration(body.ExpiresIn)*time.Second-time.Minute)
	return nil
}
