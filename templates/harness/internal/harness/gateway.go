package harness

import (
	"crypto/subtle"
	"net/http"
	"net/url"
)

// RunGateway is the only north-south entry point. It binds each session to a
// tenant before the brain runs. A tenant cannot read another tenant's session.
func RunGateway(cfg Config) error {
	mux := http.NewServeMux()
	Health(mux)
	client := NewClient()

	mux.HandleFunc("POST /v1/tasks", func(w http.ResponseWriter, r *http.Request) {
		token := r.Header.Get("X-Harness-Token")
		if subtle.ConstantTimeCompare([]byte(token), []byte(cfg.GatewayToken)) != 1 {
			WriteJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid client token"})
			return
		}
		tenant := r.Header.Get("X-Harness-Tenant")
		if tenant == "" {
			WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "X-Harness-Tenant is required"})
			return
		}
		var req struct {
			SessionID string `json:"session_id"`
			Input     string `json:"input"`
		}
		if err := ReadJSON(r, &req); err != nil || req.Input == "" {
			WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "input is required"})
			return
		}
		sessionID := req.SessionID
		if sessionID == "" {
			sessionID = NewSessionID()
		}
		base := cfg.SessionURL + "/v1/sessions/" + url.PathEscape(sessionID)

		// Admission control: identity, tenant binding, and a per-tenant token
		// budget all happen before the brain is allowed to run.
		estimate := int64(len(req.Input)/4 + 256)
		var budget struct {
			Remaining int64 `json:"remaining"`
		}
		if err := PostJSON(r.Context(), client, cfg.ServiceToken, base+"/consume",
			map[string]any{"tokens": estimate, "tenant": tenant}, &budget); err != nil {
			WriteJSON(w, http.StatusTooManyRequests, map[string]string{"error": "token budget exhausted"})
			return
		}

		var out map[string]any
		if err := PostJSON(r.Context(), client, cfg.ServiceToken, cfg.BrainURL+"/v1/tasks",
			map[string]any{"session_id": sessionID, "input": req.Input, "tenant": tenant}, &out); err != nil {
			WriteJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return
		}
		out["tenant"] = tenant
		EmitEvent(cfg, "gateway.task", map[string]any{
			"session_id": sessionID, "tenant": tenant, "remaining": budget.Remaining,
			"status": out["status"], "steps": out["steps"],
		})
		Audit(r.Context(), cfg, "gateway.task", map[string]any{
			"session_id": sessionID, "tenant": tenant, "remaining": budget.Remaining,
		})
		WriteJSON(w, http.StatusOK, out)
	})

	// GET /v1/tenants reports per-tenant budget consumption.
	mux.HandleFunc("GET /v1/tenants", func(w http.ResponseWriter, r *http.Request) {
		var out map[string]any
		if err := GetJSON(r.Context(), client, cfg.ServiceToken,
			cfg.SessionURL+"/v1/tenants", &out); err != nil {
			WriteJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return
		}
		WriteJSON(w, http.StatusOK, out)
	})

	return Run(cfg.HTTPAddr, mux)
}
