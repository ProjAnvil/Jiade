// Workload identity. OpenBao owns the root key and the long-lived provider
// credential. The identity service issues five-minute X.509 SVIDs after
// attesting the caller with kernel peer credentials on a Unix socket. Every
// peer call uses mutual TLS instead of a shared bearer token.
package harness

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	trustDomain   = "spiffe://harness.local/"
	svidTTL       = 5 * time.Minute
	svidRenewAt   = 4 * time.Minute
	openbaoSecret = "secret/data/harness"
)

type bao struct {
	url    string
	token  string
	client *http.Client
}

func (b *bao) call(ctx context.Context, method, path string, payload, out any) (int, error) {
	var body io.Reader
	if payload != nil {
		data, err := json.Marshal(payload)
		if err != nil {
			return 0, err
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(b.url, "/")+path, body)
	if err != nil {
		return 0, err
	}
	req.Header.Set("X-Vault-Token", b.token)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := b.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return resp.StatusCode, err
	}
	if out != nil && len(data) > 0 {
		_ = json.Unmarshal(data, out)
	}
	return resp.StatusCode, nil
}

type openbaoState struct {
	RootToken string `json:"root_token"`
	UnsealKey string `json:"unseal_key"`
}

// bootstrapOpenBao initializes, unseals, mounts KV v2, and returns a usable
// client. The root token and unseal key live on the identity container's own
// volume. OpenBao keeps the CA key and the provider credential in KV v2.
func bootstrapOpenBao(ctx context.Context, url, statePath string) (*bao, error) {
	log.Printf("openbao: bootstrapping %s state=%s", url, statePath)
	b := &bao{url: url, client: &http.Client{Timeout: 10 * time.Second}}
	var state openbaoState
	if data, err := os.ReadFile(statePath); err == nil {
		_ = json.Unmarshal(data, &state)
	}
	var initStatus struct {
		Initialized bool `json:"initialized"`
	}
	for i := 0; i < 60; i++ {
		if _, err := b.call(ctx, http.MethodGet, "/v1/sys/init", nil, &initStatus); err == nil {
			break
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Second):
		}
	}
	log.Printf("openbao: initialized=%v", initStatus.Initialized)
	if !initStatus.Initialized {
		var created struct {
			KeysBase64 []string `json:"keys_base64"`
			RootToken  string   `json:"root_token"`
		}
		status, err := b.call(ctx, http.MethodPut, "/v1/sys/init",
			map[string]any{"secret_shares": 1, "secret_threshold": 1}, &created)
		if err != nil || status >= 300 || len(created.KeysBase64) == 0 || created.RootToken == "" {
			return nil, fmt.Errorf("openbao init failed: status=%d err=%v", status, err)
		}
		log.Printf("openbao: init status=%d root_token=%t keys=%d err=%v", status, created.RootToken != "", len(created.KeysBase64), err)
		state = openbaoState{RootToken: created.RootToken, UnsealKey: created.KeysBase64[0]}
		data, _ := json.Marshal(state)
		if err := os.MkdirAll(filepath.Dir(statePath), 0o755); err != nil {
			return nil, err
		}
		if err := os.WriteFile(statePath, data, 0o600); err != nil {
			return nil, err
		}
	}
	b.token = state.RootToken
	if b.token == "" {
		return nil, errors.New("openbao root token is unavailable after init")
	}
	// Wait for the seal to open. A restarted OpenBao always needs the key.
	for i := 0; i < 60; i++ {
		var health struct {
			Sealed      bool `json:"sealed"`
			Initialized bool `json:"initialized"`
		}
		status, err := b.call(ctx, http.MethodGet, "/v1/sys/health", nil, &health)
		if err == nil && status >= 200 && status < 300 && health.Initialized && !health.Sealed {
			break
		}
		_, _ = b.call(ctx, http.MethodPut, "/v1/sys/unseal",
			map[string]any{"key": state.UnsealKey}, nil)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
	mountStatus, mountErr := b.call(ctx, http.MethodPost, "/v1/sys/mounts/secret",
		map[string]any{"type": "kv", "options": map[string]any{"version": "2"}}, nil)
	log.Printf("openbao: KV mount status=%d err=%v", mountStatus, mountErr)
	return b, nil
}

var (
	caMu     sync.Mutex
	caKey    *ecdsa.PrivateKey
	caCert   *x509.Certificate
	caPEM    []byte
	baoState *bao
)

func loadCA(ctx context.Context, cfg Config) error {
	caMu.Lock()
	defer caMu.Unlock()
	if caKey != nil {
		return nil
	}
	b, err := bootstrapOpenBao(ctx,
		Env("HARNESS_OPENBAO_URL", "http://openbao:8200"),
		Env("HARNESS_OPENBAO_STATE", "/data/openbao-state.json"))
	if err != nil {
		return err
	}
	var stored struct {
		Data struct {
			Data struct {
				CAKey       string `json:"ca_key"`
				CACert      string `json:"ca_cert"`
				ProviderKey string `json:"provider_key"`
			} `json:"data"`
		} `json:"data"`
	}
	status, err := b.call(ctx, http.MethodGet, "/v1/"+openbaoSecret, nil, &stored)
	if err != nil {
		return err
	}
	log.Printf("identity: KV read status=%d", status)
	data := stored.Data.Data
	if status == 200 && data.CAKey != "" && data.CACert != "" {
		block, _ := pem.Decode([]byte(data.CAKey))
		if block == nil {
			return errors.New("stored CA key is not PEM")
		}
		key, err := x509.ParseECPrivateKey(block.Bytes)
		if err != nil {
			return err
		}
		certBlock, _ := pem.Decode([]byte(data.CACert))
		if certBlock == nil {
			return errors.New("stored CA certificate is not PEM")
		}
		cert, err := x509.ParseCertificate(certBlock.Bytes)
		if err != nil {
			return err
		}
		caKey, caCert, caPEM = key, cert, []byte(data.CACert)
		baoState = b
		return nil
	}

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return err
	}
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "harness.local workload root"},
		NotBefore:             now.Add(-time.Minute),
		NotAfter:              now.Add(10 * 365 * 24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign | x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return err
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return err
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return err
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	payload := map[string]any{
		"ca_key":       string(keyPEM),
		"ca_cert":      string(certPEM),
		"provider_key": cfg.ProviderKey,
	}
	status, err = b.call(ctx, http.MethodPost, "/v1/"+openbaoSecret,
		map[string]any{"data": payload}, nil)
	if err != nil || status >= 300 {
		return fmt.Errorf("store CA material in openbao: status=%d err=%v", status, err)
	}
	caKey, caCert, caPEM = key, cert, certPEM
	baoState = b
	return nil
}

type svidBundle struct {
	SpiffeID  string `json:"spiffe_id"`
	CertPEM   string `json:"certificate"`
	KeyPEM    string `json:"private_key"`
	BundlePEM string `json:"bundle"`
	ExpiresAt string `json:"expires_at"`
}

func issueSVID(role string) (svidBundle, error) {
	caMu.Lock()
	defer caMu.Unlock()
	if caKey == nil || caCert == nil {
		return svidBundle{}, errors.New("CA is not initialized")
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return svidBundle{}, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return svidBundle{}, err
	}
	spiffe := trustDomain + role
	uri, err := url.Parse(spiffe)
	if err != nil {
		return svidBundle{}, err
	}
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: strings.ReplaceAll(role, "/", "-")},
		URIs:         []*url.URL{uri},
		NotBefore:    now.Add(-30 * time.Second),
		NotAfter:     now.Add(svidTTL),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, &key.PublicKey, caKey)
	if err != nil {
		return svidBundle{}, err
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return svidBundle{}, err
	}
	recordIssuance(tmpl.SerialNumber, spiffe, tmpl.NotAfter)
	return svidBundle{
		SpiffeID:  spiffe,
		CertPEM:   string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		KeyPEM:    string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})),
		BundlePEM: string(caPEM),
		ExpiresAt: tmpl.NotAfter.UTC().Format(time.RFC3339),
	}, nil
}

// recordIssuance keeps a serial ledger so an identity can be revoked before
// its five-minute TTL expires.
func recordIssuance(serial *big.Int, spiffeID string, expires time.Time) {
	if s := ActiveStore(); s != nil {
		_ = s.RecordIssuance(context.Background(), serial.Text(16), spiffeID, expires)
	}
}

func revokedSerials() []string {
	s := ActiveStore()
	if s == nil {
		return []string{}
	}
	list, err := s.RevokedSerials(context.Background())
	if err != nil {
		return []string{}
	}
	return list
}

// issueHostCert signs a short-lived leaf for the egress gateway's TLS
// interception. It carries a SPIFFE URI so the mTLS peer verifier accepts it.
func issueHostCert(host string) (svidBundle, error) {
	caMu.Lock()
	defer caMu.Unlock()
	if caKey == nil || caCert == nil {
		return svidBundle{}, errors.New("CA is not initialized")
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return svidBundle{}, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return svidBundle{}, err
	}
	uri, err := url.Parse(trustDomain + "egress/mitm")
	if err != nil {
		return svidBundle{}, err
	}
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: host},
		DNSNames:     []string{host},
		URIs:         []*url.URL{uri},
		NotBefore:    now.Add(-30 * time.Second),
		NotAfter:     now.Add(svidTTL),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, &key.PublicKey, caKey)
	if err != nil {
		return svidBundle{}, err
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return svidBundle{}, err
	}
	recordIssuance(tmpl.SerialNumber, trustDomain+"egress/mitm", tmpl.NotAfter)
	return svidBundle{
		SpiffeID:  trustDomain + "egress/mitm",
		CertPEM:   string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		KeyPEM:    string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})),
		BundlePEM: string(caPEM),
		ExpiresAt: tmpl.NotAfter.UTC().Format(time.RFC3339),
	}, nil
}

// identityMap resolves an attested Unix peer UID to a workload role.
func identityMap() map[uint32]string {
	out := map[uint32]string{}
	for _, entry := range strings.Split(Env("HARNESS_IDENTITY_MAP", ""), ",") {
		parts := strings.SplitN(strings.TrimSpace(entry), "=", 2)
		if len(parts) != 2 {
			continue
		}
		var uid uint32
		if _, err := fmt.Sscanf(parts[0], "%d", &uid); err == nil {
			out[uid] = parts[1]
		}
	}
	return out
}

type peerUIDKey struct{}

// RunIdentity serves the Workload API on a shared Unix socket and the
// governance API on mTLS. It also self-issues its own SVID.
func RunIdentity(cfg Config) error {
	log.Printf("identity: starting role=%s", cfg.Role)
	ctx := context.Background()
	if err := loadCA(ctx, cfg); err != nil {
		return err
	}
	log.Printf("identity: CA ready")
	// OpenBao is an external image and has no harness binary to emit a
	// heartbeat. The identity service reports its health to the collector.
	go func() {
		ticker := time.NewTicker(10 * time.Second)
		defer ticker.Stop()
		for {
			var health struct {
				Sealed      bool `json:"sealed"`
				Initialized bool `json:"initialized"`
			}
			status, err := baoState.call(context.Background(), http.MethodGet, "/v1/sys/health", nil, &health)
			ok := err == nil && status == 200 && health.Initialized && !health.Sealed
			span := Span{
				TraceID: randomID(16), SpanID: randomID(8), Name: "service.heartbeat",
				Service: "openbao", Start: time.Now().UTC().Format(time.RFC3339Nano),
				Status: "ok", Attributes: map[string]any{
					"role": "openbao", "spiffe_id": "", "mtls": false, "openbao_ok": ok,
				},
			}
			if !ok {
				span.Status = "error"
			}
			EmitSpan(cfg, span)
			<-ticker.C
		}
	}()
	self, err := issueSVID("governance/identity")
	if err != nil {
		return err
	}
	if err := installSVID(self); err != nil {
		return err
	}
	go renewSVID("governance/identity")
	startCRLLoop()

	socket := Env("HARNESS_WORKLOAD_SOCKET", "/run/identity/workload.sock")
	if err := os.MkdirAll(filepath.Dir(socket), 0o777); err != nil {
		return err
	}
	_ = os.Remove(socket)
	ln, err := net.Listen("unix", socket)
	if err != nil {
		return err
	}
	defer ln.Close()
	if err := os.Chmod(socket, 0o777); err != nil {
		return err
	}
	log.Printf("identity: workload api listening on %s", socket)
	workloadMux := http.NewServeMux()
	workloadMux.HandleFunc("GET /v1/workload/x509", func(w http.ResponseWriter, r *http.Request) {
		uid, _ := r.Context().Value(peerUIDKey{}).(uint32)
		role, ok := identityMap()[uid]
		if !ok {
			WriteJSON(w, http.StatusForbidden, map[string]string{"error": fmt.Sprintf("unattested uid %d", uid)})
			return
		}
		spiffeID := trustDomain + role
		if s := ActiveStore(); s != nil && s.IdentityRevoked(r.Context(), spiffeID) {
			WriteJSON(w, http.StatusForbidden, map[string]string{"error": "workload identity is revoked"})
			return
		}
		bundle, err := issueSVID(role)
		if err != nil {
			WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		WriteJSON(w, http.StatusOK, bundle)
	})
	workloadMux.HandleFunc("GET /v1/workload/bundle", func(w http.ResponseWriter, _ *http.Request) {
		WriteJSON(w, http.StatusOK, map[string]string{"bundle": string(caPEM)})
	})
	workloadMux.HandleFunc("GET /v1/workload/crl", func(w http.ResponseWriter, _ *http.Request) {
		WriteJSON(w, http.StatusOK, map[string]any{"revoked_serials": revokedSerials()})
	})
	workloadSrv := &http.Server{
		Handler: workloadMux,
		ConnContext: func(ctx context.Context, c net.Conn) context.Context {
			if uid, ok := peerUID(c); ok {
				return context.WithValue(ctx, peerUIDKey{}, uid)
			}
			return ctx
		},
	}
	go func() { _ = workloadSrv.Serve(ln) }()

	mux := http.NewServeMux()
	Health(mux)
	mux.HandleFunc("GET /v1/identity/bundle", func(w http.ResponseWriter, _ *http.Request) {
		WriteJSON(w, http.StatusOK, map[string]string{"bundle": string(caPEM)})
	})
	mux.HandleFunc("GET /v1/identity/status", func(w http.ResponseWriter, _ *http.Request) {
		WriteJSON(w, http.StatusOK, map[string]any{
			"spiffe_id": currentSPIFFE(), "workloads": len(identityMap()),
			"ttl_seconds": int(svidTTL.Seconds()),
		})
	})
	mux.HandleFunc("GET /v1/provider-key", func(w http.ResponseWriter, r *http.Request) {
		if PeerSPIFFE(r) != trustDomain+"governance/secrets-broker" {
			WriteJSON(w, http.StatusForbidden, map[string]string{"error": "provider key is restricted"})
			return
		}
		WriteJSON(w, http.StatusOK, map[string]string{"key": cfg.ProviderKey})
	})
	mux.HandleFunc("GET /v1/secrets/provider", func(w http.ResponseWriter, r *http.Request) {
		if PeerSPIFFE(r) != trustDomain+"governance/secrets-broker" {
			WriteJSON(w, http.StatusForbidden, map[string]string{"error": "provider key is restricted"})
			return
		}
		WriteJSON(w, http.StatusOK, map[string]string{"key": cfg.ProviderKey})
	})
	mux.HandleFunc("GET /v1/crl", func(w http.ResponseWriter, _ *http.Request) {
		WriteJSON(w, http.StatusOK, map[string]any{"revoked_serials": revokedSerials()})
	})
	mux.HandleFunc("POST /v1/revoke", func(w http.ResponseWriter, r *http.Request) {
		if PeerRole(r) != "operator/console" {
			WriteJSON(w, http.StatusForbidden, map[string]string{"error": "revocation is restricted"})
			return
		}
		var req struct {
			SpiffeID string `json:"spiffe_id"`
			Reason   string `json:"reason"`
		}
		if err := ReadJSON(r, &req); err != nil || req.SpiffeID == "" {
			WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "spiffe_id is required"})
			return
		}
		s := ActiveStore()
		if s == nil {
			WriteJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "revocation store unavailable"})
			return
		}
		if req.Reason == "" {
			req.Reason = "operator revocation"
		}
		serials, err := s.RevokeSPIFFE(r.Context(), req.SpiffeID, req.Reason)
		if err != nil {
			WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		EmitEvent(cfg, "identity.revoked", map[string]any{
			"spiffe_id": req.SpiffeID, "reason": req.Reason, "serials": len(serials),
		})
		Audit(r.Context(), cfg, "identity.revoked", map[string]any{
			"spiffe_id": req.SpiffeID, "serials": len(serials),
		})
		WriteJSON(w, http.StatusOK, map[string]any{
			"spiffe_id": req.SpiffeID, "revoked_serials": serials,
		})
	})
	mux.HandleFunc("POST /v1/unrevoke", func(w http.ResponseWriter, r *http.Request) {
		if PeerRole(r) != "operator/console" {
			WriteJSON(w, http.StatusForbidden, map[string]string{"error": "revocation is restricted"})
			return
		}
		var req struct {
			SpiffeID string `json:"spiffe_id"`
		}
		if err := ReadJSON(r, &req); err != nil || req.SpiffeID == "" {
			WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "spiffe_id is required"})
			return
		}
		s := ActiveStore()
		if s == nil {
			WriteJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "revocation store unavailable"})
			return
		}
		if err := s.UnrevokeSPIFFE(r.Context(), req.SpiffeID); err != nil {
			WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		EmitEvent(cfg, "identity.unrevoked", map[string]any{"spiffe_id": req.SpiffeID})
		WriteJSON(w, http.StatusOK, map[string]any{"spiffe_id": req.SpiffeID, "revoked": false})
	})
	mux.HandleFunc("POST /v1/issue-host-cert", func(w http.ResponseWriter, r *http.Request) {
		if PeerSPIFFE(r) != trustDomain+"egress/egress-gateway" {
			WriteJSON(w, http.StatusForbidden, map[string]string{"error": "host certificate is restricted"})
			return
		}
		var req struct {
			Host string `json:"host"`
		}
		if err := ReadJSON(r, &req); err != nil || req.Host == "" {
			WriteJSON(w, http.StatusBadRequest, map[string]string{"error": "host is required"})
			return
		}
		bundle, err := issueHostCert(req.Host)
		if err != nil {
			WriteJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		EmitEvent(cfg, "identity.host_cert", map[string]any{"host": req.Host, "ttl_seconds": int(svidTTL.Seconds())})
		WriteJSON(w, http.StatusOK, bundle)
	})
	return Run(cfg.HTTPAddr, ServiceAuth("", mux))
}

// InitWorkloadIdentity fetches the process SVID before any peer call. The
// identity service initializes its own state inside RunIdentity.
func InitWorkloadIdentity(cfg Config) error {
	SetActiveConfig(cfg)
	if !MTLSEnabled() || cfg.Role == "identity" {
		return nil
	}
	socket := Env("HARNESS_WORKLOAD_SOCKET", "/run/identity/workload.sock")
	client := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", socket)
			},
		},
		Timeout: 5 * time.Second,
	}
	var last error
	for i := 0; i < 60; i++ {
		resp, err := client.Get("http://identity/v1/workload/x509")
		if err == nil {
			var bundle svidBundle
			data, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
			resp.Body.Close()
			if readErr == nil && resp.StatusCode == 200 && json.Unmarshal(data, &bundle) == nil {
				if err := installSVID(bundle); err == nil {
					go renewSVID(strings.TrimPrefix(bundle.SpiffeID, trustDomain))
					startCRLLoop()
					return nil
				}
			}
			last = fmt.Errorf("workload api status %d", resp.StatusCode)
			if resp.StatusCode == http.StatusForbidden {
				return fmt.Errorf("workload identity refused: %s", strings.TrimSpace(string(data)))
			}
		} else {
			last = err
		}
		select {
		case <-time.After(time.Second):
		case <-context.Background().Done():
			return last
		}
	}
	return fmt.Errorf("workload identity unavailable: %w", last)
}

func renewSVID(role string) {
	ticker := time.NewTicker(svidRenewAt)
	defer ticker.Stop()
	for range ticker.C {
		var bundle svidBundle
		if role == "governance/identity" {
			var err error
			bundle, err = issueSVID(role)
			if err != nil {
				continue
			}
		} else {
			socket := Env("HARNESS_WORKLOAD_SOCKET", "/run/identity/workload.sock")
			client := &http.Client{
				Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					return (&net.Dialer{}).DialContext(ctx, "unix", socket)
				}},
				Timeout: 5 * time.Second,
			}
			resp, err := client.Get("http://identity/v1/workload/x509")
			if err != nil {
				continue
			}
			data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
			resp.Body.Close()
			if json.Unmarshal(data, &bundle) != nil {
				continue
			}
		}
		_ = installSVID(bundle)
	}
}
