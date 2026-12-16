package auth

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

const (
	Issuer   = "rpg-auth"
	Audience = "rpg"
	// TableAudience — кому предъявляют пропуск к столу. Другой адресат, поэтому
	// с пропуском нельзя прийти в ядро, а с входом человека — к столу.
	TableAudience = "rpg-table"
)

// Claims — что написано в токене. Человек и сервис различаются полем kind:
// токеном сервиса нельзя притвориться человеком, и наоборот.
type Claims struct {
	jwt.RegisteredClaims
	Kind  string `json:"kind"`            // user | service
	Name  string `json:"name,omitempty"`  // имя человека
	Scope string `json:"scope,omitempty"` // права сервиса через пробел
	// Пропуск к столу (kind = table): к какой комнате и оставлять ли запись.
	Room string `json:"room,omitempty"`
	Keep bool   `json:"keep,omitempty"`
}

// Signer подписывает токены закрытым ключом. Ключ лежит файлом, а не в базе:
// так он не попадает в её резервные копии.
type Signer struct {
	key *ecdsa.PrivateKey
	id  string
}

// LoadSigner читает ключ, а при первом запуске создаёт его.
func LoadSigner(path string) (*Signer, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		if raw, err = createKey(path); err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}
	block, _ := pem.Decode(raw)
	if block == nil {
		return nil, fmt.Errorf("%s: это не ключ в формате PEM", path)
	}
	key, err := x509.ParseECPrivateKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	public, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(public)
	return &Signer{key: key, id: base64.RawURLEncoding.EncodeToString(sum[:9])}, nil
}

func createKey(path string) ([]byte, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	der, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, err
	}
	raw := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der})
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	return raw, os.WriteFile(path, raw, 0o600)
}

func (s *Signer) sign(claims Claims, life time.Duration, now time.Time) (string, error) {
	claims.Issuer = Issuer
	if claims.Audience == nil {
		claims.Audience = jwt.ClaimStrings{Audience}
	}
	claims.IssuedAt = jwt.NewNumericDate(now)
	claims.ExpiresAt = jwt.NewNumericDate(now.Add(life))
	token := jwt.NewWithClaims(jwt.SigningMethodES256, claims)
	token.Header["kid"] = s.id
	return token.SignedString(s.key)
}

// service проверяет токен сервиса и возвращает его права.
func (s *Signer) service(raw string) ([]string, error) {
	var claims Claims
	_, err := jwt.ParseWithClaims(raw, &claims, func(*jwt.Token) (any, error) { return &s.key.PublicKey, nil },
		jwt.WithValidMethods([]string{"ES256"}), jwt.WithIssuer(Issuer), jwt.WithAudience(Audience),
		jwt.WithExpirationRequired())
	if err != nil {
		return nil, err
	}
	if claims.Kind != "service" {
		return nil, errors.New("это токен человека")
	}
	return strings.Fields(claims.Scope), nil
}

// jwks — открытый ключ в стандартном виде: им остальные сервисы проверяют токены.
func (s *Signer) jwks() (map[string]any, error) {
	public, err := s.key.PublicKey.ECDH()
	if err != nil {
		return nil, err
	}
	point := public.Bytes() // 0x04 ‖ X ‖ Y
	encode := base64.RawURLEncoding.EncodeToString
	return map[string]any{"keys": []map[string]string{{
		"kty": "EC", "crv": "P-256", "use": "sig", "alg": "ES256", "kid": s.id,
		"x": encode(point[1:33]), "y": encode(point[33:65]),
	}}}, nil
}
