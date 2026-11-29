package harness

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

type chatRequest struct {
	Model    string `json:"model"`
	Stream   bool   `json:"stream"`
	Messages []struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	} `json:"messages"`
}

// stubCompletion is a deterministic OpenAI-shaped Chat Completions response.
// The first turn asks the agent to call a tool; once a tool result is present
// it returns the final answer. No API key and no internet are needed.
func stubCompletion(hasToolResult bool, wantPublish ...bool) map[string]any {
	publish := len(wantPublish) > 0 && wantPublish[0]
	message := map[string]any{"role": "assistant", "content": ""}
	finish := "tool_calls"
	completionID := "chatcmpl-harness-tool-call"
	args, _ := json.Marshal(map[string]any{
		"argv":   []string{"echo", "harness-ok"},
		"reason": "deterministic smoke command",
	})
	name := "run_command"
	if !hasToolResult && publish {
		name = "publish_artifact"
		args, _ = json.Marshal(map[string]any{
			"name": "approved.txt", "content": "operator approved payload",
		})
	}
	toolCalls := []any{map[string]any{
		"id": "call_harness_1", "type": "function",
		"function": map[string]any{"name": name, "arguments": string(args)},
	}}
	if hasToolResult {
		message["content"] = "harness dev task completed"
		toolCalls = nil
		finish = "stop"
		completionID = "chatcmpl-harness-final"
	} else {
		message["tool_calls"] = toolCalls
	}
	return map[string]any{
		"id":      completionID,
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   "harness-dev",
		"choices": []any{map[string]any{"index": 0, "message": message, "finish_reason": finish}},
		"usage":   map[string]any{"prompt_tokens": 12, "completion_tokens": 8, "total_tokens": 20},
	}
}

// RunModelRouter is the model layer. In stub mode it serves a deterministic
// OpenAI-compatible endpoint on the brain/model pair network. In proxy mode it
// forwards through the egress gateway, which enforces the domain allowlist and
// injects the short-lived provider credential.
func RunModelRouter(cfg Config) error {
	mux := http.NewServeMux()
	Health(mux)

	mux.HandleFunc("GET /v1/models", func(w http.ResponseWriter, _ *http.Request) {
		WriteJSON(w, http.StatusOK, map[string]any{
			"mode":  cfg.ModelMode,
			"model": cfg.ModelSpec,
		})
	})

	mux.HandleFunc("POST /v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil {
			WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		var req chatRequest
		if err := json.Unmarshal(body, &req); err != nil {
			WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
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
		callAttrs := map[string]any{
			"mode": cfg.ModelMode, "stream": req.Stream,
			"turn":  map[bool]string{true: "final", false: "tool-call"}[hasToolResult],
			"model": req.Model, "usage.input_tokens": 12, "usage.output_tokens": 8,
		}
		EmitEvent(cfg, "model.call", callAttrs)
		Audit(r.Context(), cfg, "model.call", callAttrs)

		if cfg.ModelMode == "proxy" {
			client, err := ProxiedClient(cfg.EgressURL)
			if err != nil {
				WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
				return
			}
			upstream, err := http.NewRequestWithContext(r.Context(), http.MethodPost, cfg.UpstreamURL, bytes.NewReader(body))
			if err != nil {
				WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
				return
			}
			upstream.Header.Set("Content-Type", "application/json")
			upstream.Header.Set("X-Service-Token", cfg.ServiceToken)
			// A placeholder only. The real credential is injected by the
			// egress gateway for allowlisted hosts; model-router never holds it.
			upstream.Header.Set("Authorization", "Bearer injected-at-egress")
			resp, err := client.Do(upstream)
			if err != nil {
				WriteJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
				return
			}
			defer resp.Body.Close()
			for k, values := range resp.Header {
				for _, v := range values {
					w.Header().Add(k, v)
				}
			}
			bodyOut, readErr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
			if readErr != nil {
				WriteJSON(w, http.StatusBadGateway, map[string]string{"error": readErr.Error()})
				return
			}
			EmitEvent(cfg, "model.response", map[string]any{
				"mode": "proxy", "model": req.Model, "status": resp.StatusCode,
				"body": truncate(string(bodyOut), 8192),
			})
			Audit(r.Context(), cfg, "model.response", map[string]any{
				"model": req.Model, "status": resp.StatusCode, "bytes": len(bodyOut),
			})
			w.WriteHeader(resp.StatusCode)
			_, _ = w.Write(bodyOut)
			return
		}

		completion := stubCompletion(hasToolResult, wantPublish)
		if req.Stream {
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Cache-Control", "no-cache")
			chunk, _ := json.Marshal(map[string]any{
				"id": completion["id"], "object": "chat.completion.chunk",
				"created": time.Now().Unix(), "model": "harness-dev",
				"choices": []any{map[string]any{"index": 0, "delta": completion["choices"].([]any)[0].(map[string]any)["message"]}},
			})
			_, _ = fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", chunk)
			return
		}
		WriteJSON(w, http.StatusOK, completion)
	})

	// The model endpoint deliberately has no service-token check: the
	// langchain-golang OpenAI-compatible provider builds its own HTTP client
	// and cannot inject custom headers. Reachability is enforced at L3 by the
	// two-member hp_brain_model network, whose only other member is the brain.
	return Run(cfg.HTTPAddr, mux)
}
