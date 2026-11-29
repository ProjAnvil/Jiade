// Telemetry. Every workload emits OTel-shaped spans to the telemetry service,
// which is the governance-plane collector. It stores an append-only span log,
// keeps live aggregates, and exposes the console API. No vendor SDK is needed.
package harness

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Span is the wire shape used by the stack and by the console.
type Span struct {
	TraceID      string         `json:"trace_id"`
	SpanID       string         `json:"span_id"`
	ParentSpanID string         `json:"parent_span_id"`
	Name         string         `json:"name"`
	Service      string         `json:"service"`
	Start        string         `json:"start"`
	DurationMS   int64          `json:"duration_ms"`
	Status       string         `json:"status"`
	Attributes   map[string]any `json:"attributes"`
}

type traceContextKey struct{}
type traceContext struct {
	traceID  string
	parentID string
}

// NewTrace starts a root trace.
func NewTrace(ctx context.Context) context.Context {
	return context.WithValue(ctx, traceContextKey{}, traceContext{traceID: randomID(16)})
}

// WithParent carries a parent span ID into a child span.
func WithParent(ctx context.Context, parentID string) context.Context {
	tc, _ := ctx.Value(traceContextKey{}).(traceContext)
	if tc.traceID == "" {
		tc.traceID = randomID(16)
	}
	tc.parentID = parentID
	return context.WithValue(ctx, traceContextKey{}, tc)
}

func randomID(n int) string {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(buf)
}

// StartSpan begins a span and returns a finish function. The finish function
// emits the span to the collector; emission never fails the caller.
func StartSpan(ctx context.Context, cfg Config, name string, attrs map[string]any) func(error) {
	tc, _ := ctx.Value(traceContextKey{}).(traceContext)
	if tc.traceID == "" {
		tc.traceID = randomID(16)
	}
	spanID := randomID(8)
	start := time.Now().UTC()
	_ = WithParent(ctx, spanID)
	return func(err error) {
		status := "ok"
		if err != nil {
			status = "error"
			if attrs == nil {
				attrs = map[string]any{}
			}
			attrs["error"] = err.Error()
		}
		if attrs == nil {
			attrs = map[string]any{}
		}
		attrs["service.name"] = cfg.Role
		span := Span{
			TraceID: tc.traceID, SpanID: spanID, ParentSpanID: tc.parentID,
			Name: name, Service: cfg.Role, Start: start.Format(time.RFC3339Nano),
			DurationMS: time.Since(start).Milliseconds(), Status: status, Attributes: attrs,
		}
		EmitSpan(cfg, span)
	}
}

// EmitSpan sends one span to the telemetry collector.
func EmitSpan(cfg Config, span Span) {
	if cfg.TelemetryURL == "" || cfg.Role == "telemetry" {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = PostJSON(ctx, NewClient(), cfg.ServiceToken, cfg.TelemetryURL+"/v1/spans", span, nil)
	}()
}

// EmitEvent records a governance event as a span with a stable name.
func EmitEvent(cfg Config, name string, attrs map[string]any) {
	span := Span{
		TraceID: randomID(16), SpanID: randomID(8), Name: name, Service: cfg.Role,
		Start: time.Now().UTC().Format(time.RFC3339Nano), DurationMS: 0,
		Status: "ok", Attributes: attrs,
	}
	EmitSpan(cfg, span)
}

// Heartbeat reports workload health and its verified SPIFFE ID to the
// collector. It runs in every container so the console can show the mesh.
func Heartbeat(cfg Config) {
	name := cfg.ServiceName
	if name == "" {
		name = cfg.Role
	}
	go func() {
		ticker := time.NewTicker(10 * time.Second)
		defer ticker.Stop()
		for {
			EmitSpan(cfg, Span{
				TraceID: randomID(16), SpanID: randomID(8), Name: "service.heartbeat",
				Service: name, Start: time.Now().UTC().Format(time.RFC3339Nano),
				Status: "ok", Attributes: map[string]any{
					"role": name, "spiffe_id": currentSPIFFE(), "mtls": MTLSEnabled(),
				},
			})
			<-ticker.C
		}
	}()
}

type telemetryState struct {
	mu         sync.Mutex
	spans      []Span
	services   map[string]map[string]any
	pool       map[string]any
	decisions  []map[string]any
	sessions   map[string]map[string]any
	counters   map[string]int64
	latencySum int64
	latencyN   int64
	dir        string
}

func newTelemetryState(dir string) *telemetryState {
	return &telemetryState{
		services: map[string]map[string]any{}, pool: map[string]any{},
		sessions: map[string]map[string]any{}, counters: map[string]int64{}, dir: dir,
	}
}

func (s *telemetryState) add(span Span) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.spans = append(s.spans, span)
	if len(s.spans) > 2000 {
		s.spans = s.spans[len(s.spans)-1000:]
	}
	_ = AppendJSONL(s.dir, "spans", span)
	attrs := span.Attributes
	if attrs == nil {
		attrs = map[string]any{}
	}
	switch span.Name {
	case "service.heartbeat":
		role, _ := attrs["role"].(string)
		if role == "" {
			role = span.Service
		}
		s.services[role] = map[string]any{
			"spiffe_id": attrs["spiffe_id"], "last_seen": span.Start, "mtls": attrs["mtls"],
			"status_hint": span.Status,
		}
	case "sandbox.pool":
		s.pool = attrs
	case "session.event":
		id, _ := attrs["session_id"].(string)
		if id != "" {
			entry := s.sessions[id]
			if entry == nil {
				entry = map[string]any{"session_id": id, "events": int64(0), "last": ""}
				s.sessions[id] = entry
			}
			entry["events"] = entry["events"].(int64) + 1
			entry["last"] = attrs["event_type"]
		}
	}
	s.counters["spans"]++
	if strings.HasPrefix(span.Name, "gateway.task") || span.Name == "brain.task" {
		s.counters["tasks"]++
	}
	if span.Name == "model.call" {
		s.counters["model_calls"]++
	}
	if span.Name == "policy.decision" {
		s.counters["tool_calls"]++
		s.counters["policy_decisions"]++
		decision, _ := attrs["decision"].(string)
		if decision == "allow" {
			s.counters["policy_allowed"]++
		} else {
			s.counters["policy_denied"]++
		}
	}
	if span.Name == "egress.decision" {
		if allowed, _ := attrs["allowed"].(bool); allowed {
			s.counters["egress_allowed"]++
		} else {
			s.counters["egress_denied"]++
		}
	}
	if span.Name == "sandbox.exec" {
		s.counters["sandbox_exec"]++
	}
	if span.Name == "approval.requested" {
		s.counters["approvals"]++
	}
	if span.Name == "approval.decision" {
		s.counters["approval_decisions"]++
	}
	if span.Name == "identity.revoked" {
		s.counters["revocations"]++
	}
	if span.Name == "invoke_agent" {
		s.latencySum += span.DurationMS
		s.latencyN++
	}
	if span.Name == "policy.decision" || span.Name == "egress.decision" ||
		span.Name == "sandbox.exec" || span.Name == "artifact.published" ||
		span.Name == "approval.decision" || span.Name == "approval.requested" ||
		span.Name == "identity.revoked" || span.Name == "tenant.denied" ||
		span.Name == "sandbox.suspended" || span.Name == "sandbox.resumed" ||
		span.Name == "mcp.usage" || span.Name == "mcp.proxy" ||
		span.Name == "worm.object_created" || span.Name == "egress.credential_injected" ||
		span.Name == "provider.request" || span.Name == "identity.inject" ||
		span.Name == "agent.prompt" || span.Name == "model.response" ||
		span.Name == "tool.result" {
		detail := span.Name
		for _, key := range []string{"tool", "rule", "decision", "host", "allowed", "argv", "id", "reason"} {
			if value, ok := attrs[key]; ok {
				detail += fmt.Sprintf(" %s=%v", key, value)
			}
		}
		s.decisions = append(s.decisions, map[string]any{
			"type": span.Name, "time": span.Start, "detail": detail,
		})
		if len(s.decisions) > 200 {
			s.decisions = s.decisions[len(s.decisions)-100:]
		}
	}
}

func (s *telemetryState) overview() map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	services := make([]map[string]any, 0, len(s.services))
	for name, info := range s.services {
		last, _ := info["last_seen"].(string)
		status := "stale"
		if t, err := time.Parse(time.RFC3339Nano, last); err == nil && time.Since(t) < 35*time.Second {
			status = "ok"
		}
		if hint, _ := info["status_hint"].(string); hint != "ok" {
			status = "error"
		}
		spiffe, _ := info["spiffe_id"].(string)
		services = append(services, map[string]any{
			"name": name, "role": roleOf(name), "status": status, "spiffe_id": spiffe,
		})
	}
	sort.Slice(services, func(i, j int) bool { return services[i]["name"].(string) < services[j]["name"].(string) })
	spans := append(make([]Span, 0, len(s.spans)), s.spans...)
	if len(spans) > 80 {
		spans = spans[len(spans)-80:]
	}
	for i, j := 0, len(spans)-1; i < j; i, j = i+1, j-1 {
		spans[i], spans[j] = spans[j], spans[i]
	}
	decisions := append(make([]map[string]any, 0, len(s.decisions)), s.decisions...)
	for i, j := 0, len(decisions)-1; i < j; i, j = i+1, j-1 {
		decisions[i], decisions[j] = decisions[j], decisions[i]
	}
	sessions := make([]map[string]any, 0, len(s.sessions))
	for _, entry := range s.sessions {
		sessions = append(sessions, entry)
	}
	sort.Slice(sessions, func(i, j int) bool {
		return sessions[i]["session_id"].(string) < sessions[j]["session_id"].(string)
	})
	avg := int64(0)
	if s.latencyN > 0 {
		avg = s.latencySum / s.latencyN
	}
	return map[string]any{
		"services": services,
		"pool":     s.pool,
		"metrics": map[string]any{
			"tasks": s.counters["tasks"], "model_calls": s.counters["model_calls"],
			"tool_calls": s.counters["tool_calls"], "policy_decisions": s.counters["policy_decisions"],
			"policy_allowed": s.counters["policy_allowed"], "policy_denied": s.counters["policy_denied"],
			"egress_allowed": s.counters["egress_allowed"], "egress_denied": s.counters["egress_denied"],
			"sandbox_exec": s.counters["sandbox_exec"], "avg_latency_ms": avg,
			"approvals": s.counters["approvals"], "approval_decisions": s.counters["approval_decisions"],
			"revocations": s.counters["revocations"], "spans": s.counters["spans"],
		},
		"spans": spans, "decisions": decisions, "sessions": sessions,
	}
}

func roleOf(name string) string {
	switch {
	case name == "gateway":
		return "access"
	case name == "brain" || name == "session" || name == "model-router":
		return "control"
	case name == "policy" || name == "artifact" || strings.HasPrefix(name, "sandbox"):
		return "execution"
	case name == "egress-gateway":
		return "egress"
	default:
		return "governance"
	}
}

// RunTelemetry is the collector and console backend.
func RunTelemetry(cfg Config) error {
	mux := http.NewServeMux()
	Health(mux)
	state := newTelemetryState(filepath.Join(cfg.DataDir, "telemetry"))
	// The collector reports its own heartbeat directly; EmitSpan skips the
	// telemetry role to avoid a self-send loop.
	go func() {
		ticker := time.NewTicker(10 * time.Second)
		defer ticker.Stop()
		for {
			state.add(Span{
				TraceID: randomID(16), SpanID: randomID(8), Name: "service.heartbeat",
				Service: "telemetry", Start: time.Now().UTC().Format(time.RFC3339Nano),
				Status: "ok", Attributes: map[string]any{
					"role": "telemetry", "spiffe_id": currentSPIFFE(), "mtls": MTLSEnabled(),
				},
			})
			<-ticker.C
		}
	}()

	// PostgreSQL has no harness binary. The collector probes it directly and
	// publishes a heartbeat so the console shows all 21 workloads.
	if s := ActiveStore(); s != nil {
		go func() {
			ticker := time.NewTicker(10 * time.Second)
			defer ticker.Stop()
			for {
				status := "ok"
				if err := s.pool.Ping(context.Background()); err != nil {
					status = "error"
				}
				state.add(Span{
					TraceID: randomID(16), SpanID: randomID(8), Name: "service.heartbeat",
					Service: "postgres", Start: time.Now().UTC().Format(time.RFC3339Nano),
					Status: status, Attributes: map[string]any{
						"role": "postgres", "spiffe_id": "", "mtls": false,
					},
				})
				<-ticker.C
			}
		}()
	}

	mux.HandleFunc("POST /v1/spans", func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
		if err != nil {
			WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		var spans []Span
		if err := json.Unmarshal(data, &spans); err != nil {
			var single Span
			if err := json.Unmarshal(data, &single); err != nil || single.Name == "" {
				WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid span payload"})
				return
			}
			spans = []Span{single}
		}
		for _, span := range spans {
			state.add(span)
		}
		WriteJSON(w, http.StatusAccepted, map[string]any{"accepted": len(spans)})
	})

	// OTLP/HTTP JSON subset. Real OTel SDKs can export here without a vendor
	// SDK or a separate collector container.
	mux.HandleFunc("POST /v1/traces", func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			ResourceSpans []struct {
				Resource struct {
					Attributes []struct {
						Key   string `json:"key"`
						Value struct {
							StringValue string `json:"stringValue"`
						} `json:"value"`
					} `json:"attributes"`
				} `json:"resource"`
				ScopeSpans []struct {
					Spans []struct {
						TraceID           string `json:"traceId"`
						SpanID            string `json:"spanId"`
						ParentSpanID      string `json:"parentSpanId"`
						Name              string `json:"name"`
						StartTimeUnixNano string `json:"startTimeUnixNano"`
						EndTimeUnixNano   string `json:"endTimeUnixNano"`
						Attributes        []struct {
							Key   string `json:"key"`
							Value struct {
								StringValue string `json:"stringValue"`
								IntValue    string `json:"intValue"`
								BoolValue   bool   `json:"boolValue"`
							} `json:"value"`
						} `json:"attributes"`
					} `json:"spans"`
				} `json:"scopeSpans"`
			} `json:"resourceSpans"`
		}
		if err := ReadJSON(r, &payload); err != nil {
			WriteJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		count := 0
		for _, rs := range payload.ResourceSpans {
			service := ""
			for _, a := range rs.Resource.Attributes {
				if a.Key == "service.name" {
					service = a.Value.StringValue
				}
			}
			for _, ss := range rs.ScopeSpans {
				for _, raw := range ss.Spans {
					attrs := map[string]any{}
					for _, a := range raw.Attributes {
						if a.Value.StringValue != "" {
							attrs[a.Key] = a.Value.StringValue
						} else if a.Value.IntValue != "" {
							attrs[a.Key] = a.Value.IntValue
						} else {
							attrs[a.Key] = a.Value.BoolValue
						}
					}
					start := time.Now().UTC()
					span := Span{
						TraceID: raw.TraceID, SpanID: raw.SpanID, ParentSpanID: raw.ParentSpanID,
						Name: raw.Name, Service: service, Start: start.Format(time.RFC3339Nano),
						Status: "ok", Attributes: attrs,
					}
					state.add(span)
					count++
				}
			}
		}
		WriteJSON(w, http.StatusAccepted, map[string]any{"accepted": count})
	})

	mux.HandleFunc("GET /api/v1/overview", func(w http.ResponseWriter, _ *http.Request) {
		WriteJSON(w, http.StatusOK, state.overview())
	})
	mux.HandleFunc("GET /api/v1/traces", func(w http.ResponseWriter, r *http.Request) {
		traceID := r.URL.Query().Get("trace_id")
		state.mu.Lock()
		spans := make([]Span, 0)
		for _, span := range state.spans {
			if traceID == "" || span.TraceID == traceID {
				spans = append(spans, span)
			}
		}
		state.mu.Unlock()
		WriteJSON(w, http.StatusOK, map[string]any{"spans": spans})
	})
	mux.HandleFunc("GET /api/v1/metrics", func(w http.ResponseWriter, _ *http.Request) {
		WriteJSON(w, http.StatusOK, state.overview()["metrics"])
	})
	return Run(cfg.HTTPAddr, ServiceAuth(cfg.ServiceToken, mux))
}
