package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestScope(t *testing.T) {
	in := request{Scenario: "one", Tasks: []object{{"comment_id": "a"}}}
	if allowed("finish_comment", object{"scenario_id": "one", "comment_id": "b"}, in) || allowed("update_object", object{"scenario_id": "two"}, in) || allowed("list_comments", object{"scenario_id": "one"}, in) {
		t.Fatal("scope")
	}
}
func TestChat(t *testing.T) {
	svc := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	type args struct {
		Scenario string `json:"scenario_id"`
		Comment  string `json:"comment_id"`
	}
	mcp.AddTool(svc, &mcp.Tool{Name: "finish_comment"}, func(ctx context.Context, _ *mcp.CallToolRequest, a args) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "confirmed"}}}, nil, nil
	})
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return svc }, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer rpg_test" {
			t.Error("wrong MCP token")
		}
		handler.ServeHTTP(w, r)
	}))
	defer server.Close()
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []object
			Tools    []object
		}
		if json.NewDecoder(r.Body).Decode(&body) != nil || len(body.Tools) != 1 || r.Header.Get("Authorization") != "Bearer test" {
			t.Error("invalid model request")
			w.WriteHeader(400)
			return
		}
		if len(body.Messages) == 2 {
			w.Write([]byte(`{"choices":[{"message":{"tool_calls":[{"id":"x","function":{"name":"finish_comment","arguments":"{\"scenario_id\":\"one\",\"comment_id\":\"a\"}"}}]}}]}`))
			return
		}
		if !strings.Contains(body.Messages[len(body.Messages)-1]["content"].(string), "confirmed") {
			t.Error("missing tool result")
		}
		w.Write([]byte(`{"choices":[{"message":{"content":"done"}}]}`))
	}))
	defer model.Close()
	old, url := endpoint, mcpURL
	defer func() { endpoint, mcpURL = old, url }()
	endpoint, mcpURL = model.URL, server.URL
	if result := run(t.Context(), request{Scenario: "one", Tasks: []object{{"comment_id": "a"}}, Token: "rpg_test"}, "test", nil, func(string, string) {}); result != "done" {
		t.Fatal(result)
	}
}
