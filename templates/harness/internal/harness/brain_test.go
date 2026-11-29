package harness

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/projanvil/langchain-golang/core/messages"
)

// TestBrainToolLoop proves the langchain-golang agent loop works end to end
// offline: the OpenAI-compatible provider talks to a stub model router, the
// stub asks for a tool, and that tool is dispatched through the policy gateway
// rather than executed inside the brain.
func TestBrainToolLoop(t *testing.T) {
	var actions []actionRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/chat/completions":
			var req chatRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("decode chat request: %v", err)
				return
			}
			hasToolResult := false
			for _, m := range req.Messages {
				if m.Role == "tool" {
					hasToolResult = true
				}
			}
			WriteJSON(w, http.StatusOK, stubCompletion(hasToolResult))
		case "/v1/actions":
			var req actionRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("decode action request: %v", err)
				return
			}
			actions = append(actions, req)
			WriteJSON(w, http.StatusOK, map[string]any{"status": "completed", "rule": "allow-echo", "output": "harness-ok"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	cfg := Config{
		ServiceToken: "test-token",
		ModelBaseURL: server.URL + "/v1",
		PolicyURL:    server.URL,
		AuditURL:     "",
	}
	agent, err := newBrainAgent(cfg, "sess-test", "default")
	if err != nil {
		t.Fatalf("newBrainAgent: %v", err)
	}
	out, err := agent.Invoke(context.Background(), []messages.Message{messages.Human("run echo")})
	if err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	if len(actions) != 1 {
		t.Fatalf("policy gateway calls = %d, want 1", len(actions))
	}
	if actions[0].Tool != "run_command" {
		t.Fatalf("tool = %q, want run_command", actions[0].Tool)
	}
	if got := messages.Text(out[len(out)-1]); got != "harness dev task completed" {
		t.Fatalf("final answer = %q", got)
	}
}
