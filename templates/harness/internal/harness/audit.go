package harness

import (
	"context"
	"net/http"
	"path/filepath"
	"time"
)

// RunAudit is the governance sink. Agents can append evidence but cannot read
// or rewrite it. Evidence is written to PostgreSQL and mirrored into the WORM
// object store, which has no update or delete endpoint.
func RunAudit(cfg Config) error {
	mux := http.NewServeMux()
	Health(mux)
	dir := filepath.Join(cfg.DataDir, "audit")

	mux.HandleFunc("POST /v1/events", func(w http.ResponseWriter, r *http.Request) {
		var event map[string]any
		if err := ReadJSON(r, &event); err != nil {
			WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		if err := AppendJSONL(dir, "events", event); err != nil {
			WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		key := time.Now().UTC().Format("20060102T150405.000000000") + "-" + randomID(6)
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		if err := PutJSON(ctx, NewClient(), cfg.ServiceToken,
			cfg.WormURL+"/v1/objects/audit/"+key, event, nil); err != nil {
			WriteJSON(w, http.StatusBadGateway, map[string]string{"error": "WORM mirror failed: " + err.Error()})
			return
		}
		WriteJSON(w, http.StatusCreated, map[string]any{"stored": true})
	})

	mux.HandleFunc("GET /v1/chain", func(w http.ResponseWriter, r *http.Request) {
		out := map[string]any{"backend": "jsonl"}
		if s := ActiveStore(); s != nil {
			chain, err := s.AuditChain(r.Context())
			if err == nil {
				out = chain
				out["backend"] = "postgres"
			}
		}
		WriteJSON(w, http.StatusOK, out)
	})

	return Run(cfg.HTTPAddr, ServiceAuth(cfg.ServiceToken, mux))
}
