// Package harness implements the control-plane services of the personal/dev
// harness-agent stack. Every service is a mode of the same binary; the
// network policy decides which modes can talk to each other.
package harness

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Config is the per-container configuration. Each container receives only the
// variables it needs; the long-lived provider key is deliberately absent from
// brain, policy, sandbox, and gateway.
type Config struct {
	ServiceToken        string
	GatewayToken        string
	BrainURL            string
	SessionURL          string
	PolicyURL           string
	SandboxURL          string
	ArtifactURL         string
	AuditURL            string
	EgressURL           string
	SecretsURL          string
	DataDir             string
	TokenBudget         int64
	ModelMode           string
	ModelSpec           string
	ModelName           string
	UpstreamURL         string
	ToolRulesFile       string
	AllowlistFile       string
	DenyCIDRsFile       string
	InjectFile          string
	ProviderKey         string
	HTTPAddr            string
	Role                string
	IdentityURL         string
	ModelBaseURL        string
	ManagerURL          string
	TelemetryURL        string
	ConsoleURL          string
	GatewayURL          string
	WebDir              string
	ServiceName         string
	Tenant              string
	ExecTimeoutMS       int
	SandboxLeaseSeconds int
	WormURL             string
	MCPURL              string
	PoolSize            int
}

// Env reads an environment variable with a development fallback.
func Env(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

// LoadConfig reads the environment into a Config.
func LoadConfig() Config {
	return Config{
		ServiceToken:        Env("HARNESS_SERVICE_TOKEN", "dev-service-token"),
		GatewayToken:        Env("HARNESS_GATEWAY_TOKEN", "dev-gateway-token"),
		BrainURL:            Env("HARNESS_BRAIN_URL", "https://brain:8080"),
		SessionURL:          Env("HARNESS_SESSION_URL", "https://session:8080"),
		PolicyURL:           Env("HARNESS_POLICY_URL", "https://policy:8080"),
		SandboxURL:          Env("HARNESS_SANDBOX_URL", "https://sandbox-1:8080"),
		ArtifactURL:         Env("HARNESS_ARTIFACT_URL", "https://artifact:8080"),
		AuditURL:            Env("HARNESS_AUDIT_URL", "https://audit:8080"),
		EgressURL:           Env("HARNESS_EGRESS_URL", "https://egress-gateway:3128"),
		SecretsURL:          Env("HARNESS_SECRETS_URL", "https://secrets-broker:8080"),
		DataDir:             Env("HARNESS_DATA_DIR", "/data"),
		TokenBudget:         envInt64("HARNESS_TOKEN_BUDGET", 20000),
		ModelMode:           Env("HARNESS_MODEL_MODE", "stub"),
		ModelSpec:           Env("HARNESS_MODEL_SPEC", "groq:harness-dev"),
		ModelName:           Env("HARNESS_MODEL_NAME", "harness-dev"),
		UpstreamURL:         Env("HARNESS_UPSTREAM_URL", "http://api.openai.com/v1/chat/completions"),
		ToolRulesFile:       Env("HARNESS_TOOL_RULES", "policy/tool-rules.yaml"),
		AllowlistFile:       Env("HARNESS_ALLOWLIST_FILE", "deploy/egress/allowlist.conf"),
		DenyCIDRsFile:       Env("HARNESS_DENY_CIDRS_FILE", "deploy/egress/deny-cidrs.conf"),
		InjectFile:          Env("HARNESS_INJECT_FILE", "deploy/egress/inject-hosts.conf"),
		ProviderKey:         Env("HARNESS_PROVIDER_KEY", "dev-provider-key"),
		HTTPAddr:            Env("HARNESS_HTTP_ADDR", ":8080"),
		Role:                Env("HARNESS_ROLE", ""),
		IdentityURL:         Env("HARNESS_IDENTITY_URL", "https://identity:8080"),
		ModelBaseURL:        Env("HARNESS_MODEL_BASE_URL", "https://model-router:8080/v1"),
		ManagerURL:          Env("HARNESS_MANAGER_URL", "https://sandbox-manager:8080"),
		TelemetryURL:        Env("HARNESS_TELEMETRY_URL", "https://telemetry:8080"),
		ConsoleURL:          Env("HARNESS_CONSOLE_URL", "https://console:8080"),
		GatewayURL:          Env("HARNESS_GATEWAY_URL", "https://gateway:8080"),
		WebDir:              Env("HARNESS_WEB_DIR", "/app/web"),
		ServiceName:         Env("HARNESS_SERVICE_NAME", ""),
		Tenant:              Env("HARNESS_TENANT", "default"),
		ExecTimeoutMS:       int(envInt64("HARNESS_EXEC_TIMEOUT_MS", 300000)),
		SandboxLeaseSeconds: int(envInt64("HARNESS_SANDBOX_LEASE_SECONDS", 3600)),
		WormURL:             Env("HARNESS_WORM_URL", "https://worm-store:8080"),
		MCPURL:              Env("HARNESS_MCP_URL", "https://mcp-server:8080"),
		PoolSize:            int(envInt64("HARNESS_POOL_SIZE", 3)),
	}
}

func envInt64(key string, fallback int64) int64 {
	var v int64
	if _, err := fmt.Sscanf(os.Getenv(key), "%d", &v); err == nil && v > 0 {
		return v
	}
	return fallback
}

// Health registers the unauthenticated liveness endpoint used by Compose
// healthchecks. Internal business endpoints are protected by service auth.
func Health(mux *http.ServeMux) {
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		WriteJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
}

// ServiceAuth enforces a verified workload SVID on every endpoint except
// /healthz. When the mesh is disabled it falls back to the legacy token, which
// is used only by the offline unit tests.
func ServiceAuth(token string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			next.ServeHTTP(w, r)
			return
		}
		if MTLSEnabled() {
			if PeerSPIFFE(r) == "" {
				WriteJSON(w, http.StatusUnauthorized, map[string]string{"error": "workload SVID required"})
				return
			}
			next.ServeHTTP(w, r)
			return
		}
		got := r.Header.Get("X-Service-Token")
		if subtle.ConstantTimeCompare([]byte(got), []byte(token)) != 1 {
			WriteJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid service token"})
			return
		}
		next.ServeHTTP(w, r)
	})
}

var (
	activeCfg   Config
	activeOnce  sync.Once
	activeGuard sync.Mutex
)

// SetActiveConfig records the process config so Run can start heartbeats.
func SetActiveConfig(cfg Config) {
	activeGuard.Lock()
	if cfg.ServiceName == "" {
		cfg.ServiceName = cfg.Role
	}
	activeCfg = cfg
	activeGuard.Unlock()
}

// Run serves handler until the process is stopped. It switches to mTLS when
// the workload identity mesh is enabled and starts the telemetry heartbeat.
func Run(addr string, handler http.Handler) error {
	activeOnce.Do(func() {
		activeGuard.Lock()
		cfg := activeCfg
		activeGuard.Unlock()
		if cfg.Role != "" && cfg.Role != "telemetry" {
			Heartbeat(cfg)
		}
	})
	if MTLSEnabled() {
		return RunSecure(addr, handler)
	}
	srv := &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	return srv.ListenAndServe()
}

// RunPlain serves HTTP without mTLS. It is used only by the local upstream
// fixture, which receives an already-decrypted request from the egress proxy.
func RunPlain(addr string, handler http.Handler) error {
	srv := &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
	}
	return srv.ListenAndServe()
}

// WriteJSON writes a JSON response.
func WriteJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// ReadJSON decodes a JSON request body.
func ReadJSON(r *http.Request, dst any) error {
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	if err := dec.Decode(dst); err != nil {
		return err
	}
	return nil
}

// NewClient returns a client with a bounded timeout and no environment proxy.
// Peer calls always use this client; proxied calls use ProxiedClient instead.
func NewClient() *http.Client {
	if MTLSEnabled() {
		return MTLSClient()
	}
	return &http.Client{Timeout: 15 * time.Second}
}

// ProxiedClient routes every request through the default-deny egress gateway.
// It is used only by model-router and policy; internal peer calls never use it.
func ProxiedClient(proxyURL string) (*http.Client, error) {
	u, err := url.Parse(proxyURL)
	if err != nil {
		return nil, err
	}
	transport := &http.Transport{Proxy: http.ProxyURL(u)}
	if MTLSEnabled() {
		transport.TLSClientConfig = TLSClientConfig()
	}
	return &http.Client{Transport: transport, Timeout: 30 * time.Second}, nil
}

// PostJSON posts payload to url with the workload token and decodes the reply.
func PostJSON(ctx context.Context, client *http.Client, token, url string, payload, out any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Service-Token", token)
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("POST %s: status %d: %s", url, resp.StatusCode, strings.TrimSpace(string(data)))
	}
	if out != nil && len(data) > 0 {
		return json.Unmarshal(data, out)
	}
	return nil
}

// PutJSON sends a JSON PUT with the workload token and decodes the reply.
func PutJSON(ctx context.Context, client *http.Client, token, url string, payload, out any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Service-Token", token)
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("PUT %s: status %d: %s", url, resp.StatusCode, strings.TrimSpace(string(data)))
	}
	if out != nil && len(data) > 0 {
		return json.Unmarshal(data, out)
	}
	return nil
}

// GetJSON gets url with the workload token and decodes the reply.
func GetJSON(ctx context.Context, client *http.Client, token, url string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("X-Service-Token", token)
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("GET %s: status %d: %s", url, resp.StatusCode, strings.TrimSpace(string(data)))
	}
	if out != nil && len(data) > 0 {
		return json.Unmarshal(data, out)
	}
	return nil
}

var appendMu sync.Mutex

// AppendJSONL appends one event to an append-only log. It never truncates or
// rewrites the file, which is what makes session replay and audit evidence
// possible without a database.
func AppendJSONL(dir, name string, value any) error {
	if s := ActiveStore(); s != nil {
		if table, _ := classify(dir, name); table != "" {
			return s.Append(context.Background(), dir, name, value)
		}
	}
	appendMu.Lock()
	defer appendMu.Unlock()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	path := filepath.Join(dir, name+".jsonl")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	line, err := json.Marshal(value)
	if err != nil {
		return err
	}
	_, err = f.Write(append(line, '\n'))
	return err
}

// ReadJSONL replays an append-only log.
func ReadJSONL(dir, name string) ([]map[string]any, error) {
	if s := ActiveStore(); s != nil {
		if table, _ := classify(dir, name); table != "" {
			return s.Replay(context.Background(), dir, name)
		}
	}
	data, err := os.ReadFile(filepath.Join(dir, name+".jsonl"))
	if os.IsNotExist(err) {
		return []map[string]any{}, nil
	}
	if err != nil {
		return nil, err
	}
	out := []map[string]any{}
	for _, line := range bytes.Split(data, []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var event map[string]any
		if err := json.Unmarshal(line, &event); err != nil {
			return nil, err
		}
		out = append(out, event)
	}
	return out, nil
}

// Audit emits a best-effort governance event. A broken audit sink must not
// fail the control plane, but a missing service token is a deployment error.
func Audit(ctx context.Context, cfg Config, eventType string, fields map[string]any) {
	if cfg.AuditURL == "" {
		return
	}
	if fields == nil {
		fields = map[string]any{}
	}
	EmitEvent(cfg, "audit."+eventType, fields)
	event := map[string]any{
		"type":      eventType,
		"timestamp": time.Now().UTC().Format(time.RFC3339Nano),
	}
	for k, v := range fields {
		event[k] = v
	}
	if err := PostJSON(ctx, NewClient(), cfg.ServiceToken, cfg.AuditURL+"/v1/events", event, nil); err != nil {
		log.Printf("audit: event delivery failed: %v", err)
	}
}

// NewSessionID returns a random session identifier.
func NewSessionID() string {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("sess-%d", time.Now().UnixNano())
	}
	return "sess-" + hex.EncodeToString(buf)
}
