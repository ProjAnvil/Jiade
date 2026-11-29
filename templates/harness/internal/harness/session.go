package harness

import (
	"context"
	"net/http"
	"path/filepath"
	"regexp"
	"sync"
	"time"
)

var unsafeName = regexp.MustCompile(`[^A-Za-z0-9_.-]`)

// safeName prevents a caller-supplied session id from escaping the data dir.
func safeName(s string) string {
	if s == "" {
		return "_empty"
	}
	return unsafeName.ReplaceAllString(s, "_")
}

type budgetLedger struct {
	mu     sync.Mutex
	budget int64
	used   map[string]int64
}

func newBudgetLedger(cfg Config) *budgetLedger {
	return &budgetLedger{budget: cfg.TokenBudget, used: map[string]int64{}}
}

func (l *budgetLedger) consume(ctx context.Context, tenant, sessionID string, tokens int64) (int64, bool) {
	if s := ActiveStore(); s != nil {
		remaining, ok, err := s.ConsumeTenant(ctx, tenant, sessionID, tokens, l.budget)
		if err == nil {
			return remaining, ok
		}
		remaining, ok, err = s.Consume(ctx, sessionID, tokens, l.budget)
		if err == nil {
			return remaining, ok
		}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if tokens < 0 {
		tokens = 0
	}
	key := tenant + ":" + sessionID
	remaining := l.budget - l.used[key]
	if tokens > remaining {
		return remaining, false
	}
	l.used[key] += tokens
	return l.budget - l.used[key], true
}

// RunSession owns the append-only event log and the per-tenant token budget.
// Events are never updated or deleted, so a task can be replayed from them.
func RunSession(cfg Config) error {
	mux := http.NewServeMux()
	Health(mux)
	ledger := newBudgetLedger(cfg)
	dir := filepath.Join(cfg.DataDir, "sessions")

	mux.HandleFunc("POST /v1/sessions/{id}/events", func(w http.ResponseWriter, r *http.Request) {
		id := safeName(r.PathValue("id"))
		var event map[string]any
		if err := ReadJSON(r, &event); err != nil {
			WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		event["timestamp"] = time.Now().UTC().Format(time.RFC3339Nano)
		event["session_id"] = id
		if tenant, _ := event["tenant"].(string); tenant == "" {
			if header := r.Header.Get("X-Harness-Tenant"); header != "" {
				event["tenant"] = header
			}
		}
		EmitEvent(cfg, "session.event", map[string]any{
			"session_id": id, "event_type": event["type"],
			"tenant": event["tenant"], "timestamp": event["timestamp"],
		})
		if err := AppendJSONL(dir, id, event); err != nil {
			WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		WriteJSON(w, http.StatusCreated, map[string]any{"stored": true})
	})

	// Tenant isolation: a caller that asserts a tenant can read only sessions
	// bound to that tenant. Gateway rejects requests without the header.
	mux.HandleFunc("GET /v1/sessions/{id}/events", func(w http.ResponseWriter, r *http.Request) {
		id := safeName(r.PathValue("id"))
		caller := r.Header.Get("X-Harness-Tenant")
		if s := ActiveStore(); s != nil && caller != "" {
			owner, err := s.SessionTenant(r.Context(), id)
			if err != nil {
				WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
				return
			}
			if owner != "" && owner != caller {
				EmitEvent(cfg, "tenant.denied", map[string]any{
					"session_id": id, "owner": owner, "caller": caller,
				})
				WriteJSON(w, http.StatusForbidden, map[string]string{"error": "session belongs to another tenant"})
				return
			}
		}
		events, err := ReadJSONL(dir, id)
		if err != nil {
			WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		WriteJSON(w, http.StatusOK, map[string]any{"events": events, "count": len(events)})
	})

	mux.HandleFunc("POST /v1/sessions/{id}/consume", func(w http.ResponseWriter, r *http.Request) {
		id := safeName(r.PathValue("id"))
		var req struct {
			Tokens int64  `json:"tokens"`
			Tenant string `json:"tenant"`
		}
		if err := ReadJSON(r, &req); err != nil {
			WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		tenant := req.Tenant
		if tenant == "" {
			tenant = r.Header.Get("X-Harness-Tenant")
		}
		if tenant == "" {
			tenant = "default"
		}
		remaining, ok := ledger.consume(r.Context(), tenant, id, req.Tokens)
		if !ok {
			WriteJSON(w, http.StatusPaymentRequired, map[string]any{"error": "token budget exhausted", "remaining": remaining})
			return
		}
		_ = AppendJSONL(dir, id, map[string]any{
			"type": "budget.consumed", "tokens": req.Tokens, "tenant": tenant,
			"remaining": remaining, "timestamp": time.Now().UTC().Format(time.RFC3339Nano),
		})
		Audit(r.Context(), cfg, "session.budget", map[string]any{
			"session_id": id, "tenant": tenant, "remaining": remaining,
		})
		WriteJSON(w, http.StatusOK, map[string]any{"remaining": remaining, "tenant": tenant})
	})

	mux.HandleFunc("GET /v1/tenants", func(w http.ResponseWriter, r *http.Request) {
		s := ActiveStore()
		if s == nil {
			WriteJSON(w, http.StatusOK, map[string]any{"tenants": []any{}})
			return
		}
		usage, err := s.TenantUsage(r.Context())
		if err != nil {
			WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		WriteJSON(w, http.StatusOK, map[string]any{"tenants": usage})
	})

	return Run(cfg.HTTPAddr, ServiceAuth(cfg.ServiceToken, mux))
}
