// Package masterapi ходит во внешний API мастера (/api/v1) с его токеном.
package masterapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

const maxBody = 20 << 20

var idShape = regexp.MustCompile(`^[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}$`)

// Client — один человек со своим токеном. Сам токен наружу не отдаёт и не пишет в журнал.
type Client struct {
	base          string
	authorization string
	http          *http.Client
}

func New(base, authorization string, client *http.Client) *Client {
	return &Client{base: strings.TrimRight(base, "/"), authorization: authorization, http: client}
}

// Error — отказ API: текст пригоден для показа модели.
type Error struct {
	Status int
	Detail string
}

func (e *Error) Error() string { return fmt.Sprintf("API ответил %d: %s", e.Status, e.Detail) }

// Path собирает адрес из частей. Части с id проверяются, чтобы в путь не попало лишнее.
func Path(parts ...string) string {
	escaped := make([]string, len(parts))
	for i, part := range parts {
		escaped[i] = url.PathEscape(part)
	}
	return "/" + strings.Join(escaped, "/")
}

// CheckIDs отклоняет то, что не похоже на id объекта.
func CheckIDs(ids ...string) error {
	for _, id := range ids {
		if !idShape.MatchString(id) {
			return fmt.Errorf("это не id: %q. Возьмите id из списка объектов", id)
		}
	}
	return nil
}

// Kinds — виды объектов, которые знает API.
var Kinds = []string{"locations", "npcs", "items", "characters", "notes", "expositions"}

// CheckKind отклоняет незнакомый вид: он уходит в путь запроса.
func CheckKind(kind string) error {
	if !slices.Contains(Kinds, kind) {
		return fmt.Errorf("нет вида %q. Есть: %s", kind, strings.Join(Kinds, ", "))
	}
	return nil
}

func (c *Client) do(ctx context.Context, method, path string, query url.Values, body any) ([]byte, string, error) {
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, "", err
		}
		reader = bytes.NewReader(raw)
	}
	target := c.base + path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, target, reader)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("Authorization", c.authorization)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, "", ctx.Err()
		}
		return nil, "", errors.New("сайт не отвечает, попробуйте ещё раз позже")
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, maxBody+1))
	if err != nil {
		return nil, "", err
	}
	if len(raw) > maxBody {
		return nil, "", errors.New("ответ слишком большой, запросите меньше объектов")
	}
	if res.StatusCode >= 300 {
		return nil, "", &Error{Status: res.StatusCode, Detail: detail(raw)}
	}
	return raw, res.Header.Get("Content-Type"), nil
}

// JSON — запрос с ответом в JSON.
func (c *Client) JSON(ctx context.Context, method, path string, query url.Values, body any) (json.RawMessage, error) {
	raw, _, err := c.do(ctx, method, path, query, body)
	if err != nil {
		return nil, err
	}
	if !json.Valid(raw) {
		return nil, errors.New("сайт ответил не по форме")
	}
	return raw, nil
}

// File — запрос с ответом-файлом: содержимое и его тип.
func (c *Client) File(ctx context.Context, path string) ([]byte, string, error) {
	return c.do(ctx, http.MethodGet, path, nil, nil)
}

func detail(raw []byte) string {
	var body struct {
		Detail json.RawMessage `json:"detail"`
	}
	if json.Unmarshal(raw, &body) != nil || len(body.Detail) == 0 {
		return "без пояснений"
	}
	var text string
	if json.Unmarshal(body.Detail, &text) == nil {
		return text
	}
	return string(body.Detail)
}
