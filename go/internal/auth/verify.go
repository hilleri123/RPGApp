package auth

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// Verifier проверяет токены открытым ключом. Ключ берёт по адресу один раз и помнит:
// дальше auth может лежать.
type Verifier struct {
	URL  string
	HTTP *http.Client

	mu    sync.Mutex
	keys  map[string]*ecdsa.PublicKey
	asked time.Time
}

// Не чаще: иначе токен с выдуманным ключом гонял бы нас за ключами на каждый запрос.
const keysEvery = 10 * time.Second

// Ticket проверяет пропуск к столу.
func (v *Verifier) Ticket(ctx context.Context, raw string) (Claims, error) {
	var claims Claims
	_, err := jwt.ParseWithClaims(raw, &claims, func(token *jwt.Token) (any, error) {
		id, _ := token.Header["kid"].(string)
		return v.key(ctx, id)
	}, jwt.WithValidMethods([]string{"ES256"}), jwt.WithIssuer(Issuer), jwt.WithAudience(TableAudience),
		jwt.WithExpirationRequired())
	if err == nil && (claims.Kind != "table" || claims.Room == "") {
		err = errors.New("это не пропуск к столу")
	}
	return claims, err
}

// Service проверяет токен сервиса и отдаёт его права.
func (v *Verifier) Service(ctx context.Context, raw string) ([]string, error) {
	var claims Claims
	_, err := jwt.ParseWithClaims(raw, &claims, func(token *jwt.Token) (any, error) {
		id, _ := token.Header["kid"].(string)
		return v.key(ctx, id)
	}, jwt.WithValidMethods([]string{"ES256"}), jwt.WithIssuer(Issuer), jwt.WithAudience(Audience),
		jwt.WithExpirationRequired())
	if err == nil && claims.Kind != "service" {
		err = errors.New("это не токен сервиса")
	}
	return strings.Fields(claims.Scope), err
}

// User проверяет короткий токен человека и отдаёт его id.
func (v *Verifier) User(ctx context.Context, raw string) (string, error) {
	var claims Claims
	_, err := jwt.ParseWithClaims(raw, &claims, func(token *jwt.Token) (any, error) {
		id, _ := token.Header["kid"].(string)
		return v.key(ctx, id)
	}, jwt.WithValidMethods([]string{"ES256"}), jwt.WithIssuer(Issuer), jwt.WithAudience(Audience),
		jwt.WithExpirationRequired(), jwt.WithIssuedAt())
	if err == nil && (claims.Kind != "user" || claims.Subject == "") {
		err = errors.New("это не токен человека")
	}
	return claims.Subject, err
}

func (v *Verifier) key(ctx context.Context, id string) (*ecdsa.PublicKey, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.keys[id] == nil && time.Since(v.asked) >= keysEvery {
		v.asked = time.Now()
		if err := v.load(ctx); err != nil {
			return nil, err
		}
	}
	if v.keys[id] == nil {
		return nil, errors.New("неизвестный ключ")
	}
	return v.keys[id], nil
}

func (v *Verifier) load(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, v.URL, nil)
	if err != nil {
		return err
	}
	resp, err := v.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("открытый ключ: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("открытый ключ: %s", resp.Status)
	}
	var body struct {
		Keys []struct{ Kid, X, Y string }
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return fmt.Errorf("открытый ключ: %w", err)
	}
	keys := map[string]*ecdsa.PublicKey{}
	for _, k := range body.Keys {
		x, errX := base64.RawURLEncoding.DecodeString(k.X)
		y, errY := base64.RawURLEncoding.DecodeString(k.Y)
		if errX != nil || errY != nil {
			return errors.New("открытый ключ не разобрать")
		}
		key := &ecdsa.PublicKey{Curve: elliptic.P256(), X: new(big.Int).SetBytes(x), Y: new(big.Int).SetBytes(y)}
		if _, err := key.ECDH(); err != nil { // точка не на кривой
			return err
		}
		keys[k.Kid] = key
	}
	v.keys = keys
	return nil
}
