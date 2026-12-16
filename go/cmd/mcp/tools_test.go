package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	scenarioID = "11111111-1111-1111-1111-111111111111"
	objectID   = "22222222-2222-2222-2222-222222222222"
)

type call struct {
	method, path, query, auth string
	body                      map[string]any
}

type withToken struct{ token string }

func (t withToken) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+t.token)
	return http.DefaultTransport.RoundTrip(r)
}

// connect поднимает подставной /api/v1, mcp поверх него и клиента с токеном.
func connect(t *testing.T, answer http.HandlerFunc) (*mcp.ClientSession, *[]call) {
	t.Helper()
	var calls []call
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen := call{method: r.Method, path: r.URL.Path, query: r.URL.RawQuery, auth: r.Header.Get("Authorization")}
		raw, _ := io.ReadAll(r.Body)
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &seen.body); err != nil {
				t.Errorf("тело не JSON: %v", err)
			}
		}
		calls = append(calls, seen)
		answer(w, r)
	}))
	t.Cleanup(api.Close)
	front := httptest.NewServer(handler(api.URL+"/v1", slog.New(slog.DiscardHandler)))
	t.Cleanup(front.Close)
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	session, err := client.Connect(context.Background(), &mcp.StreamableClientTransport{
		Endpoint: front.URL + "/mcp", HTTPClient: &http.Client{Transport: withToken{"rpg_secret"}},
		DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session, &calls
}

func ok(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}
}

func run(t *testing.T, session *mcp.ClientSession, name string, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	result, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return result
}

func said(result *mcp.CallToolResult) string {
	var out strings.Builder
	for _, part := range result.Content {
		if text, isText := part.(*mcp.TextContent); isText {
			out.WriteString(text.Text)
		}
	}
	return out.String()
}

func TestUpdateSendsOnlyGivenFieldsWithTheCallersToken(t *testing.T) {
	session, calls := connect(t, ok(`{"id":"x"}`))
	result := run(t, session, "update_object", map[string]any{
		"scenario_id": scenarioID, "kind": "items", "id": objectID, "version": "v1",
		"fields": map[string]any{"owner": nil, "name": "Меч"}, "add_tags": []string{"находка"},
	})
	if result.IsError || said(result) != `{"id":"x"}` {
		t.Fatalf("ответ: %v %q", result.IsError, said(result))
	}
	got := (*calls)[0]
	if got.method != "PATCH" || got.path != "/v1/scenarios/"+scenarioID+"/items/"+objectID {
		t.Fatalf("запрос: %s %s", got.method, got.path)
	}
	if got.auth != "Bearer rpg_secret" {
		t.Fatalf("токен не дошёл: %q", got.auth)
	}
	owner, sent := got.body["owner"]
	if !sent || owner != nil || got.body["name"] != "Меч" || got.body["version"] != "v1" || len(got.body) != 4 {
		t.Fatalf("тело: %v", got.body)
	}
}

func TestRefusalIsExplainedToTheModel(t *testing.T) {
	session, _ := connect(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"detail":{"message":"Объект изменился","version":"v2"}}`))
	})
	result := run(t, session, "get_object", map[string]any{"scenario_id": scenarioID, "kind": "npcs", "id": objectID})
	if !result.IsError || !strings.Contains(said(result), "409") || !strings.Contains(said(result), "v2") {
		t.Fatalf("отказ не виден: %v %q", result.IsError, said(result))
	}
}

func TestIDCannotEscapeThePath(t *testing.T) {
	session, calls := connect(t, ok(`{}`))
	for _, id := range []string{"../../auth", "", objectID + "/../x"} {
		result := run(t, session, "get_object", map[string]any{"scenario_id": id, "kind": "npcs", "id": objectID})
		if !result.IsError {
			t.Errorf("id %q принят", id)
		}
	}
	for _, kind := range []string{"../../auth", "comments", ""} {
		if !run(t, session, "list_objects", map[string]any{"scenario_id": scenarioID, "kind": kind}).IsError {
			t.Errorf("вид %q принят", kind)
		}
	}
	if len(*calls) != 0 {
		t.Fatalf("до API дошло: %v", *calls)
	}
}

func TestScreenshotComesAsAnImage(t *testing.T) {
	session, _ := connect(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write([]byte("png"))
	})
	result := run(t, session, "view_screenshot", map[string]any{"scenario_id": scenarioID, "comment_id": objectID})
	image, isImage := result.Content[0].(*mcp.ImageContent)
	if !isImage || image.MIMEType != "image/png" || string(image.Data) != "png" {
		t.Fatalf("не картинка: %#v", result.Content[0])
	}
}

func TestFinishAlwaysSendsLinks(t *testing.T) {
	session, calls := connect(t, ok(`{}`))
	run(t, session, "finish_comment", map[string]any{
		"scenario_id": scenarioID, "comment_id": objectID, "answer": "Готово"})
	if links, isList := (*calls)[0].body["links"].([]any); !isList || len(links) != 0 {
		t.Fatalf("links: %v", (*calls)[0].body)
	}
}

func TestNoTokenNoEntry(t *testing.T) {
	front := httptest.NewServer(handler("http://127.0.0.1:1", slog.New(slog.DiscardHandler)))
	defer front.Close()
	for _, value := range []string{"", "Bearer eyJhbGciOi", "Basic rpg_x"} {
		req, _ := http.NewRequest(http.MethodPost, front.URL+"/mcp", strings.NewReader("{}"))
		if value != "" {
			req.Header.Set("Authorization", value)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusUnauthorized {
			t.Errorf("%q: %d", value, res.StatusCode)
		}
	}
}
