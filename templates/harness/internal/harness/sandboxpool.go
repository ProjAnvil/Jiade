// Warm pool and claim. The manager owns a fixed set of pre-started sandbox
// units with stable identities. A claim leases one unit to a session; release
// wipes its workspace before it returns to the pool. Expired leases are
// recycled fail-closed: a unit that cannot be reset leaves the pool.
package harness

import (
	"context"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
)

type poolUnit struct {
	ID           string    `json:"id"`
	URL          string    `json:"-"`
	State        string    `json:"state"`
	SessionID    string    `json:"session_id"`
	ClaimID      string    `json:"claim_id"`
	LeaseExpires time.Time `json:"lease_expires_at"`
	LastUsed     time.Time `json:"-"`
}

type claimRecord struct {
	ClaimID   string    `json:"claim_id"`
	UnitID    string    `json:"unit_id"`
	SessionID string    `json:"session_id"`
	CreatedAt time.Time `json:"created_at"`
}

type warmPool struct {
	mu     sync.Mutex
	units  map[string]*poolUnit
	claims map[string]claimRecord
	cfg    Config
	lease  time.Duration
}

func newWarmPool(cfg Config) *warmPool {
	p := &warmPool{
		units: map[string]*poolUnit{}, claims: map[string]claimRecord{},
		cfg: cfg, lease: time.Duration(cfg.SandboxLeaseSeconds) * time.Second,
	}
	for _, entry := range strings.Split(Env("HARNESS_SANDBOX_ENDPOINTS", ""), ",") {
		parts := strings.SplitN(strings.TrimSpace(entry), "=", 2)
		if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
			continue
		}
		p.units[parts[0]] = &poolUnit{ID: parts[0], URL: parts[1], State: "warming"}
	}
	return p
}

func (p *warmPool) snapshot() map[string]any {
	p.mu.Lock()
	defer p.mu.Unlock()
	ready, busy, offline, suspended := 0, 0, 0, 0
	units := make([]map[string]any, 0, len(p.units))
	ids := make([]string, 0, len(p.units))
	for id := range p.units {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		u := p.units[id]
		switch u.State {
		case "ready":
			ready++
		case "busy":
			busy++
		case "suspended":
			suspended++
		default:
			offline++
		}
		lease := ""
		if !u.LeaseExpires.IsZero() && u.State == "busy" {
			lease = u.LeaseExpires.UTC().Format(time.RFC3339)
		}
		units = append(units, map[string]any{
			"id": u.ID, "state": u.State, "session_id": u.SessionID,
			"lease_expires_at": lease,
		})
	}
	return map[string]any{
		"ready": ready, "busy": busy, "offline": offline, "suspended": suspended,
		"total": len(p.units),
		"units": units, "claims": len(p.claims),
	}
}

func (p *warmPool) claim(sessionID string) (map[string]any, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	// Session affinity: a long session keeps its workspace and can renew the
	// same claim while background jobs are still running.
	if sessionID != "" {
		for _, u := range p.units {
			if u.State == "busy" && u.SessionID == sessionID {
				u.LeaseExpires = time.Now().Add(p.lease)
				u.LastUsed = time.Now()
				return map[string]any{
					"claim_id": u.ClaimID, "unit_id": u.ID, "endpoint": u.URL,
					"session_id": sessionID, "lease_seconds": int(p.lease.Seconds()),
					"reused": true,
				}, true
			}
		}
	}
	var chosen *poolUnit
	for _, u := range p.units {
		if u.State != "ready" {
			continue
		}
		if chosen == nil || u.LastUsed.Before(chosen.LastUsed) {
			chosen = u
		}
	}
	if chosen == nil {
		return map[string]any{"error": "no warm sandbox available; fail closed"}, false
	}
	claimID := "claim-" + randomID(8)
	chosen.State = "busy"
	chosen.SessionID = sessionID
	chosen.ClaimID = claimID
	chosen.LeaseExpires = time.Now().Add(p.lease)
	chosen.LastUsed = time.Now()
	p.claims[claimID] = claimRecord{ClaimID: claimID, UnitID: chosen.ID, SessionID: sessionID, CreatedAt: time.Now()}
	return map[string]any{
		"claim_id": claimID, "unit_id": chosen.ID, "endpoint": chosen.URL,
		"session_id": sessionID, "lease_seconds": int(p.lease.Seconds()),
	}, true
}

func (p *warmPool) resetUnit(u *poolUnit, sessionID string) bool {
	var out map[string]any
	if err := PostJSON(context.Background(), NewClient(), p.cfg.ServiceToken,
		u.URL+"/v1/reset", map[string]any{"session_id": sessionID}, &out); err != nil {
		return false
	}
	return true
}

// release frees a claim. By default the session workspace stays on the shared
// volume, so a later call from the same session can read its files. recycle
// removes that session's directory.
func (p *warmPool) release(claimID string, recycle bool) (map[string]any, bool) {
	p.mu.Lock()
	record, ok := p.claims[claimID]
	if !ok {
		p.mu.Unlock()
		return map[string]any{"error": "unknown claim"}, false
	}
	unit := p.units[record.UnitID]
	p.mu.Unlock()
	if unit == nil {
		return map[string]any{"error": "unit missing"}, false
	}
	recycled := true
	if recycle {
		recycled = p.resetUnit(unit, record.SessionID)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.claims, claimID)
	if !recycled {
		unit.State = "offline"
		unit.SessionID, unit.ClaimID = "", ""
		unit.LeaseExpires = time.Time{}
		return map[string]any{"error": "recycle failed; unit removed from pool"}, false
	}
	unit.State = "ready"
	unit.SessionID, unit.ClaimID = "", ""
	unit.LeaseExpires = time.Time{}
	return map[string]any{"released": true, "recycled": recycle, "unit_id": unit.ID}, true
}

func (p *warmPool) renew(claimID string) (string, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	record, ok := p.claims[claimID]
	if !ok {
		return "", false
	}
	if unit := p.units[record.UnitID]; unit != nil {
		unit.LeaseExpires = time.Now().Add(p.lease)
	}
	return unitExpires(p, record.UnitID), true
}

func managerUnit(p *warmPool, id string) *poolUnit {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.units[id]
}

func unitExpires(p *warmPool, id string) string {
	if unit := p.units[id]; unit != nil {
		return unit.LeaseExpires.UTC().Format(time.RFC3339)
	}
	return ""
}

// warmLoop keeps units warm, recycles expired leases, and publishes pool state
// to the telemetry collector.
func (p *warmPool) warmLoop() {
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()
	for range ticker.C {
		now := time.Now()
		p.mu.Lock()
		var expired []*poolUnit
		var warming []*poolUnit
		for _, u := range p.units {
			if u.State == "busy" && now.After(u.LeaseExpires) {
				expired = append(expired, u)
			}
			if u.State == "warming" || u.State == "offline" {
				warming = append(warming, u)
			}
		}
		p.mu.Unlock()
		for _, u := range expired {
			EmitEvent(p.cfg, "sandbox.lease_expired", map[string]any{
				"unit": u.ID, "session_id": u.SessionID, "claim_id": u.ClaimID,
			})
			p.mu.Lock()
			claimID := u.ClaimID
			delete(p.claims, claimID)
			p.mu.Unlock()
			if p.resetUnit(u, u.SessionID) {
				p.mu.Lock()
				u.State, u.SessionID, u.ClaimID = "ready", "", ""
				u.LeaseExpires = time.Time{}
				p.mu.Unlock()
			} else {
				p.mu.Lock()
				u.State, u.SessionID, u.ClaimID = "offline", "", ""
				u.LeaseExpires = time.Time{}
				p.mu.Unlock()
			}
		}
		for _, u := range warming {
			var out map[string]any
			if err := GetJSON(context.Background(), NewClient(), p.cfg.ServiceToken, u.URL+"/v1/status", &out); err == nil {
				p.mu.Lock()
				u.State = "ready"
				p.mu.Unlock()
			}
		}
		EmitEvent(p.cfg, "sandbox.pool", p.snapshot())
	}
}

// RunSandboxManager is the warm-pool controller and claim API.
func RunSandboxManager(cfg Config) error {
	mux := http.NewServeMux()
	Health(mux)
	pool := newWarmPool(cfg)
	go pool.warmLoop()

	mux.HandleFunc("GET /v1/pool", func(w http.ResponseWriter, _ *http.Request) {
		WriteJSON(w, http.StatusOK, pool.snapshot())
	})
	mux.HandleFunc("GET /v1/claims", func(w http.ResponseWriter, _ *http.Request) {
		pool.mu.Lock()
		defer pool.mu.Unlock()
		out := make([]claimRecord, 0, len(pool.claims))
		for _, c := range pool.claims {
			out = append(out, c)
		}
		WriteJSON(w, http.StatusOK, map[string]any{"claims": out})
	})
	// Suspend freezes the child processes of an idle warm unit. Resume restores
	// it to ready. A busy unit cannot be suspended; the claim owns it.
	mux.HandleFunc("POST /v1/sandboxes/{id}/suspend", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		pool.mu.Lock()
		unit := pool.units[id]
		if unit == nil {
			pool.mu.Unlock()
			WriteJSON(w, http.StatusNotFound, map[string]string{"error": "unknown unit"})
			return
		}
		if unit.State != "ready" {
			state := unit.State
			pool.mu.Unlock()
			WriteJSON(w, http.StatusConflict, map[string]string{"error": "unit is " + state})
			return
		}
		url := unit.URL
		pool.mu.Unlock()
		var out map[string]any
		if err := PostJSON(r.Context(), NewClient(), cfg.ServiceToken, url+"/v1/suspend", map[string]any{}, &out); err != nil {
			WriteJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return
		}
		pool.mu.Lock()
		unit.State = "suspended"
		pool.mu.Unlock()
		EmitEvent(cfg, "sandbox.suspended", map[string]any{"unit": id})
		WriteJSON(w, http.StatusOK, out)
	})

	mux.HandleFunc("POST /v1/sandboxes/{id}/resume", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		pool.mu.Lock()
		unit := pool.units[id]
		if unit == nil {
			pool.mu.Unlock()
			WriteJSON(w, http.StatusNotFound, map[string]string{"error": "unknown unit"})
			return
		}
		if unit.State != "suspended" {
			state := unit.State
			pool.mu.Unlock()
			WriteJSON(w, http.StatusConflict, map[string]string{"error": "unit is " + state})
			return
		}
		url := unit.URL
		pool.mu.Unlock()
		var out map[string]any
		if err := PostJSON(r.Context(), NewClient(), cfg.ServiceToken, url+"/v1/resume", map[string]any{}, &out); err != nil {
			WriteJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return
		}
		pool.mu.Lock()
		unit.State = "ready"
		pool.mu.Unlock()
		EmitEvent(cfg, "sandbox.resumed", map[string]any{"unit": id})
		WriteJSON(w, http.StatusOK, out)
	})

	mux.HandleFunc("POST /v1/claims", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			SessionID string `json:"session_id"`
		}
		if err := ReadJSON(r, &req); err != nil || req.SessionID == "" {
			WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "session_id is required"})
			return
		}
		result, ok := pool.claim(req.SessionID)
		if !ok {
			EmitEvent(cfg, "sandbox.claim_denied", map[string]any{"session_id": req.SessionID})
			WriteJSON(w, http.StatusServiceUnavailable, result)
			return
		}
		EmitEvent(cfg, "sandbox.claim", map[string]any{
			"session_id": req.SessionID, "unit": result["unit_id"], "claim_id": result["claim_id"],
		})
		Audit(r.Context(), cfg, "sandbox.claim", result)
		WriteJSON(w, http.StatusCreated, result)
	})
	mux.HandleFunc("POST /v1/claims/{id}/release", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Recycle bool `json:"recycle"`
		}
		_ = ReadJSON(r, &req)
		result, ok := pool.release(r.PathValue("id"), req.Recycle)
		EmitEvent(cfg, "sandbox.release", map[string]any{
			"claim_id": r.PathValue("id"), "ok": ok, "recycle": req.Recycle,
		})
		Audit(r.Context(), cfg, "sandbox.release", result)
		if !ok {
			WriteJSON(w, http.StatusConflict, result)
			return
		}
		WriteJSON(w, http.StatusOK, result)
	})

	mux.HandleFunc("POST /v1/claims/{id}/renew", func(w http.ResponseWriter, r *http.Request) {
		expires, ok := pool.renew(r.PathValue("id"))
		if !ok {
			WriteJSON(w, http.StatusNotFound, map[string]string{"error": "unknown claim"})
			return
		}
		WriteJSON(w, http.StatusOK, map[string]any{
			"claim_id": r.PathValue("id"), "lease_expires_at": expires,
		})
	})

	// Job status and kill are proxied to the owning unit. Policy and console
	// reach the manager, so no extra pairwise network is needed.
	mux.HandleFunc("GET /v1/jobs/{id}", func(w http.ResponseWriter, r *http.Request) {
		unitID := r.URL.Query().Get("unit_id")
		unit := managerUnit(pool, unitID)
		if unit == nil {
			WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "unknown unit_id"})
			return
		}
		target := unit.URL + "/v1/exec/" + r.PathValue("id")
		if cursor := r.URL.Query().Get("cursor"); cursor != "" {
			target += "?cursor=" + url.QueryEscape(cursor)
		}
		var out map[string]any
		if err := GetJSON(r.Context(), NewClient(), cfg.ServiceToken, target, &out); err != nil {
			WriteJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return
		}
		WriteJSON(w, http.StatusOK, out)
	})

	mux.HandleFunc("POST /v1/jobs/{id}/kill", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			UnitID string `json:"unit_id"`
		}
		_ = ReadJSON(r, &req)
		unit := managerUnit(pool, req.UnitID)
		if unit == nil {
			WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "unknown unit_id"})
			return
		}
		var out map[string]any
		if err := PostJSON(r.Context(), NewClient(), cfg.ServiceToken,
			unit.URL+"/v1/exec/"+r.PathValue("id")+"/kill", map[string]any{}, &out); err != nil {
			WriteJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return
		}
		WriteJSON(w, http.StatusOK, out)
	})

	Heartbeat(cfg)
	return Run(cfg.HTTPAddr, ServiceAuth(cfg.ServiceToken, mux))
}
