package auth

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

const initDataLife = 15 * time.Minute

// Person — человек, каким его знает Telegram.
type Person struct {
	ID        int64  `json:"id"`
	FirstName string `json:"first_name"`
	LastName  string `json:"last_name,omitempty"`
	Username  string `json:"username,omitempty"`
	PhotoURL  string `json:"photo_url,omitempty"`
}

func (p Person) fullName() string {
	if name := strings.TrimSpace(p.FirstName + " " + p.LastName); name != "" {
		return name
	}
	return "Игрок"
}

// verifyInitData проверяет подпись данных, с которыми Telegram открывает мини-приложение.
func verifyInitData(initData, botToken string, now time.Time) (Person, error) {
	// С пустым токеном подпись может сделать кто угодно.
	if botToken == "" {
		return Person{}, errors.New("вход через Telegram не настроен")
	}
	values, err := url.ParseQuery(initData)
	if err != nil {
		return Person{}, errors.New("данные Telegram испорчены")
	}
	lines := make([]string, 0, len(values))
	for key := range values {
		if key != "hash" {
			lines = append(lines, key+"="+values.Get(key))
		}
	}
	sort.Strings(lines)
	want, err := hex.DecodeString(values.Get("hash"))
	if err != nil || !hmac.Equal(want, digest(digest([]byte("WebAppData"), botToken), strings.Join(lines, "\n"))) {
		return Person{}, errors.New("подпись Telegram не сошлась")
	}
	signed, err := strconv.ParseInt(values.Get("auth_date"), 10, 64)
	if err != nil || now.Sub(time.Unix(signed, 0)) > initDataLife {
		return Person{}, errors.New("данные Telegram устарели, откройте приложение заново")
	}
	var person Person
	if err := json.Unmarshal([]byte(values.Get("user")), &person); err != nil || person.ID == 0 {
		return Person{}, errors.New("в данных Telegram нет пользователя")
	}
	return person, nil
}

func digest(key []byte, text string) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(text))
	return mac.Sum(nil)
}
