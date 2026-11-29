// Operator console. The browser talks only to this service over plain HTTP on
// a localhost-published port. Every upstream call uses a workload SVID.
package harness

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func consoleProxy(w http.ResponseWriter, r *http.Request, target string, decorate func(*http.Request)) {
	data, err := io.ReadAll(io.LimitReader(r.Body, 2<<20))
	if err != nil {
		WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	req, err := http.NewRequestWithContext(r.Context(), r.Method, target, bytes.NewReader(data))
	if err != nil {
		WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if len(data) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	if decorate != nil {
		decorate(req)
	}
	resp, err := NewClient().Do(req)
	if err != nil {
		WriteJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		WriteJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(body)
}

// RunConsole serves the web client and aggregates the control-plane views.
func RunConsole(cfg Config) error {
	mux := http.NewServeMux()
	Health(mux)

	mux.HandleFunc("GET /api/v1/overview", func(w http.ResponseWriter, r *http.Request) {
		var overview map[string]any
		if err := GetJSON(r.Context(), NewClient(), cfg.ServiceToken, cfg.TelemetryURL+"/api/v1/overview", &overview); err != nil {
			WriteJSON(w, http.StatusBadGateway, map[string]string{"error": "telemetry: " + err.Error()})
			return
		}
		var pool map[string]any
		if err := GetJSON(r.Context(), NewClient(), cfg.ServiceToken, cfg.ManagerURL+"/v1/pool", &pool); err == nil {
			overview["pool"] = pool
		}
		var identity map[string]any
		if err := GetJSON(r.Context(), NewClient(), cfg.ServiceToken, cfg.IdentityURL+"/v1/identity/status", &identity); err == nil {
			overview["identity"] = identity
		}
		var approvals map[string]any
		if err := GetJSON(r.Context(), NewClient(), cfg.ServiceToken, cfg.BrainURL+"/v1/approvals", &approvals); err == nil {
			overview["approvals"] = approvals["approvals"]
		}
		var tenants map[string]any
		if err := GetJSON(r.Context(), NewClient(), cfg.ServiceToken, cfg.SessionURL+"/v1/tenants", &tenants); err == nil {
			overview["tenants"] = tenants["tenants"]
		}
		WriteJSON(w, http.StatusOK, overview)
	})

	mux.HandleFunc("GET /api/v1/traces", func(w http.ResponseWriter, r *http.Request) {
		target := cfg.TelemetryURL + "/api/v1/traces"
		if traceID := r.URL.Query().Get("trace_id"); traceID != "" {
			target += "?trace_id=" + traceID
		}
		consoleProxy(w, r, target, nil)
	})

	mux.HandleFunc("GET /api/v1/sessions/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := safeName(r.PathValue("id"))
		tenant := r.URL.Query().Get("tenant")
		if tenant == "" {
			tenant = cfg.Tenant
		}
		consoleProxy(w, r, cfg.SessionURL+"/v1/sessions/"+id+"/events", func(req *http.Request) {
			req.Header.Set("X-Harness-Tenant", tenant)
		})
	})

	mux.HandleFunc("GET /api/v1/pool", func(w http.ResponseWriter, r *http.Request) {
		consoleProxy(w, r, cfg.ManagerURL+"/v1/pool", nil)
	})

	mux.HandleFunc("GET /api/v1/metrics", func(w http.ResponseWriter, r *http.Request) {
		consoleProxy(w, r, cfg.TelemetryURL+"/api/v1/metrics", nil)
	})

	mux.HandleFunc("GET /api/v1/audit-chain", func(w http.ResponseWriter, r *http.Request) {
		consoleProxy(w, r, cfg.AuditURL+"/v1/chain", nil)
	})

	mux.HandleFunc("GET /api/v1/worm", func(w http.ResponseWriter, r *http.Request) {
		consoleProxy(w, r, cfg.WormURL+"/v1/objects/audit", nil)
	})

	mux.HandleFunc("GET /api/v1/tenants", func(w http.ResponseWriter, r *http.Request) {
		consoleProxy(w, r, cfg.SessionURL+"/v1/tenants", nil)
	})

	// HITL approvals. Resolve forwards to the brain's langgraph resume path.
	mux.HandleFunc("GET /api/v1/approvals", func(w http.ResponseWriter, r *http.Request) {
		consoleProxy(w, r, cfg.BrainURL+"/v1/approvals", nil)
	})

	mux.HandleFunc("POST /api/v1/approvals/{id}/decision", func(w http.ResponseWriter, r *http.Request) {
		id := safeName(r.PathValue("id"))
		var req struct {
			Decision string `json:"decision"`
		}
		if err := ReadJSON(r, &req); err != nil || req.Decision == "" {
			WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "decision is required"})
			return
		}
		var list struct {
			Approvals []struct {
				ApprovalID string `json:"approval_id"`
				ThreadID   string `json:"thread_id"`
				Tenant     string `json:"tenant"`
			} `json:"approvals"`
		}
		if err := GetJSON(r.Context(), NewClient(), cfg.ServiceToken, cfg.BrainURL+"/v1/approvals", &list); err != nil {
			WriteJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return
		}
		for _, a := range list.Approvals {
			if a.ApprovalID != id {
				continue
			}
			var out map[string]any
			payload := map[string]any{
				"thread_id": a.ThreadID, "approval_id": id,
				"decision": req.Decision, "tenant": a.Tenant,
			}
			body, _ := json.Marshal(payload)
			if err := PostJSON(r.Context(), NewClient(), cfg.ServiceToken,
				cfg.BrainURL+"/v1/resume", json.RawMessage(body), &out); err != nil {
				WriteJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
				return
			}
			WriteJSON(w, http.StatusOK, out)
			return
		}
		WriteJSON(w, http.StatusNotFound, map[string]string{"error": "approval not found"})
	})

	mux.HandleFunc("GET /api/v1/checkpoints/{thread}", func(w http.ResponseWriter, r *http.Request) {
		consoleProxy(w, r, cfg.BrainURL+"/v1/checkpoints/"+url.PathEscape(r.PathValue("thread")), nil)
	})

	mux.HandleFunc("POST /api/v1/revoke", func(w http.ResponseWriter, r *http.Request) {
		consoleProxy(w, r, cfg.IdentityURL+"/v1/revoke", nil)
	})

	mux.HandleFunc("POST /api/v1/unrevoke", func(w http.ResponseWriter, r *http.Request) {
		consoleProxy(w, r, cfg.IdentityURL+"/v1/unrevoke", nil)
	})

	mux.HandleFunc("GET /api/v1/crl", func(w http.ResponseWriter, r *http.Request) {
		consoleProxy(w, r, cfg.IdentityURL+"/v1/crl", nil)
	})

	mux.HandleFunc("POST /api/v1/sandboxes/{id}/suspend", func(w http.ResponseWriter, r *http.Request) {
		consoleProxy(w, r, cfg.ManagerURL+"/v1/sandboxes/"+safeName(r.PathValue("id"))+"/suspend", nil)
	})

	mux.HandleFunc("POST /api/v1/sandboxes/{id}/resume", func(w http.ResponseWriter, r *http.Request) {
		consoleProxy(w, r, cfg.ManagerURL+"/v1/sandboxes/"+safeName(r.PathValue("id"))+"/resume", nil)
	})

	// POST /api/v1/mcp -> policy /v1/actions with tool=mcp_call.
	mux.HandleFunc("POST /api/v1/mcp", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Tool      string         `json:"tool"`
			Arguments map[string]any `json:"arguments"`
		}
		if err := ReadJSON(r, &req); err != nil || req.Tool == "" {
			WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "tool is required"})
			return
		}
		payload := map[string]any{
			"session_id": "console-" + randomID(6), "tenant": cfg.Tenant,
			"tool": "mcp_call",
			"args": map[string]any{"tool": req.Tool, "arguments": req.Arguments},
		}
		body, _ := json.Marshal(payload)
		out := map[string]any{}
		if err := PostJSON(r.Context(), NewClient(), cfg.ServiceToken,
			cfg.PolicyURL+"/v1/actions", json.RawMessage(body), &out); err != nil {
			WriteJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return
		}
		WriteJSON(w, http.StatusOK, out)
	})

	// Long commands. The console starts a background job through the policy
	// gateway and polls the manager; no HTTP request stays open for the
	// duration of the command.
	mux.HandleFunc("POST /api/v1/exec", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Argv          []string `json:"argv"`
			SessionID     string   `json:"session_id"`
			WriteStdoutTo string   `json:"write_stdout_to"`
			TimeoutMS     int      `json:"timeout_ms"`
		}
		if err := ReadJSON(r, &req); err != nil || len(req.Argv) == 0 {
			WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "argv is required"})
			return
		}
		if req.SessionID == "" {
			req.SessionID = "exec-" + randomID(8)
		}
		payload := map[string]any{
			"session_id": req.SessionID, "tenant": cfg.Tenant,
			"tool": "run_command_async",
			"args": map[string]any{
				"argv": req.Argv, "write_stdout_to": req.WriteStdoutTo,
				"async": true, "timeout_ms": req.TimeoutMS,
			},
		}
		body, _ := json.Marshal(payload)
		var out struct {
			Status string `json:"status"`
			Output string `json:"output"`
			Rule   string `json:"rule"`
		}
		if err := PostJSON(r.Context(), NewClient(), cfg.ServiceToken,
			cfg.PolicyURL+"/v1/actions", json.RawMessage(body), &out); err != nil {
			WriteJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return
		}
		if out.Status != "completed" && out.Status != "allowed" {
			WriteJSON(w, http.StatusForbidden, out)
			return
		}
		var job map[string]any
		if json.Unmarshal([]byte(out.Output), &job) != nil {
			WriteJSON(w, http.StatusBadGateway, map[string]any{"error": "invalid job payload", "output": out.Output})
			return
		}
		job["session_id"] = req.SessionID
		WriteJSON(w, http.StatusAccepted, job)
	})

	mux.HandleFunc("GET /api/v1/exec/{id}", func(w http.ResponseWriter, r *http.Request) {
		target := cfg.ManagerURL + "/v1/jobs/" + url.PathEscape(r.PathValue("id")) +
			"?unit_id=" + url.QueryEscape(r.URL.Query().Get("unit_id")) +
			"&cursor=" + url.QueryEscape(r.URL.Query().Get("cursor"))
		consoleProxy(w, r, target, nil)
	})

	mux.HandleFunc("POST /api/v1/exec/{id}/kill", func(w http.ResponseWriter, r *http.Request) {
		unitID := r.URL.Query().Get("unit_id")
		body, _ := json.Marshal(map[string]any{"unit_id": unitID})
		req, err := http.NewRequestWithContext(r.Context(), http.MethodPost,
			cfg.ManagerURL+"/v1/jobs/"+url.PathEscape(r.PathValue("id"))+"/kill",
			bytes.NewReader(body))
		if err != nil {
			WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := NewClient().Do(req)
		if err != nil {
			WriteJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		WriteJSON(w, http.StatusOK, out)
	})

	mux.HandleFunc("POST /api/v1/tasks", func(w http.ResponseWriter, r *http.Request) {
		tenant := r.Header.Get("X-Harness-Tenant")
		if tenant == "" {
			tenant = cfg.Tenant
		}
		consoleProxy(w, r, cfg.GatewayURL+"/v1/tasks", func(req *http.Request) {
			req.Header.Set("X-Harness-Token", cfg.GatewayToken)
			req.Header.Set("X-Harness-Tenant", tenant)
		})
	})

	// Static web client. Directory traversal is blocked by cleaning the path.
	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		rel := strings.TrimPrefix(r.URL.Path, "/")
		if rel == "" {
			rel = "index.html"
		}
		clean := filepath.Clean(rel)
		if strings.HasPrefix(clean, "..") || filepath.IsAbs(clean) {
			http.NotFound(w, r)
			return
		}
		full := filepath.Join(cfg.WebDir, clean)
		data, err := os.ReadFile(full)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		switch filepath.Ext(full) {
		case ".html":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
		case ".js":
			w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
		case ".css":
			w.Header().Set("Content-Type", "text/css; charset=utf-8")
		}
		_, _ = w.Write(data)
	})

	Heartbeat(cfg)
	srv := &http.Server{
		Addr:              cfg.HTTPAddr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
	}
	return srv.ListenAndServe()
}
