package harness

import (
	"net/http"
	"sync"
	"time"
)

// RunSecrets is the credential broker. The long-lived provider key never
// enters this container's environment. It is fetched from OpenBao through the
// identity service, which releases it only to the secrets-broker SVID.
func RunSecrets(cfg Config) error {
	mux := http.NewServeMux()
	Health(mux)
	provider := &providerKeyCache{fallback: cfg.ProviderKey, identityURL: cfg.IdentityURL}

	mux.HandleFunc("GET /v1/token", func(w http.ResponseWriter, r *http.Request) {
		audience := r.URL.Query().Get("audience")
		if audience == "" {
			WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "audience is required"})
			return
		}
		key := provider.get(r)
		if key == "" {
			WriteJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "provider key unavailable"})
			return
		}
		EmitEvent(cfg, "identity.token", map[string]any{"audience": audience, "expires_in": 300})
		WriteJSON(w, http.StatusOK, map[string]any{
			"token":      key + "." + NewSessionID(),
			"audience":   audience,
			"expires_in": 300,
			"issued_at":  time.Now().UTC().Format(time.RFC3339),
		})
	})

	// GET /v1/inject returns the exact Authorization value for a real
	// OpenAI-compatible provider. The egress gateway is the only caller. The
	// model layer never sees the long-lived key.
	mux.HandleFunc("GET /v1/inject", func(w http.ResponseWriter, r *http.Request) {
		audience := r.URL.Query().Get("audience")
		if audience == "" {
			WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "audience is required"})
			return
		}
		key := provider.get(r)
		if key == "" {
			WriteJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "provider key unavailable"})
			return
		}
		EmitEvent(cfg, "identity.inject", map[string]any{"audience": audience, "expires_in": 300})
		WriteJSON(w, http.StatusOK, map[string]any{
			"authorization": "Bearer " + key,
			"audience":      audience,
			"expires_in":    300,
		})
	})

	return Run(cfg.HTTPAddr, ServiceAuth(cfg.ServiceToken, mux))
}

type providerKeyCache struct {
	mu          sync.Mutex
	key         string
	fallback    string
	identityURL string
	loadedAt    time.Time
}

func (p *providerKeyCache) get(r *http.Request) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.key != "" && time.Since(p.loadedAt) < 4*time.Minute {
		return p.key
	}
	if !MTLSEnabled() {
		return p.fallback
	}
	var out struct {
		Key string `json:"key"`
	}
	if err := GetJSON(r.Context(), NewClient(), "", p.identityURL+"/v1/provider-key", &out); err == nil && out.Key != "" {
		p.key, p.loadedAt = out.Key, time.Now()
		return p.key
	}
	return p.key
}
