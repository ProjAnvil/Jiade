package harness

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
)

// RunMockUpstream is a local plaintext HTTPS-port fixture. It lets the
// topology test prove that the egress gateway injects a short-lived
// credential into an intercepted TLS request without internet access. It also
// serves an OpenAI-compatible endpoint so HARNESS_MODEL_MODE=proxy can be
// exercised against a local provider.
func RunMockUpstream(cfg Config) error {
	mux := http.NewServeMux()
	Health(mux)
	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		EmitEvent(cfg, "mock.request", map[string]any{
			"host": r.Host, "authorization": r.Header.Get("Authorization"),
		})
		WriteJSON(w, http.StatusOK, map[string]any{
			"host":          r.Host,
			"authorization": r.Header.Get("Authorization"),
			"injected":      r.Header.Get("Authorization") != "",
		})
	})

	mux.HandleFunc("POST /v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		var req chatRequest
		_ = json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req)
		hasToolResult := false
		wantPublish := false
		for _, m := range req.Messages {
			if m.Role == "tool" {
				hasToolResult = true
			}
			var text string
			if json.Unmarshal(m.Content, &text) == nil && strings.Contains(strings.ToLower(text), "publish") {
				wantPublish = true
			}
		}
		auth := r.Header.Get("Authorization")
		EmitEvent(cfg, "provider.request", map[string]any{
			"host": r.Host, "model": req.Model, "authorization": auth,
			"has_tool_result": hasToolResult, "injected": auth != "",
		})
		WriteJSON(w, http.StatusOK, stubCompletion(hasToolResult, wantPublish))
	})

	Heartbeat(cfg)
	// The intercepted upstream request is plaintext and carries no SVID.
	// The egress gateway already authenticated and authorized the caller.
	return RunPlain(cfg.HTTPAddr, mux)
}
