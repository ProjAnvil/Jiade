package harness

import (
	"bufio"
	"context"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

func readList(path string) ([]string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		out = append(out, line)
	}
	return out, nil
}

func parseCIDRs(entries []string) ([]*net.IPNet, error) {
	var out []*net.IPNet
	for _, entry := range entries {
		_, network, err := net.ParseCIDR(entry)
		if err != nil {
			return nil, fmt.Errorf("invalid CIDR %q: %w", entry, err)
		}
		out = append(out, network)
	}
	return out, nil
}

func matchDomain(host string, patterns []string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	for _, pattern := range patterns {
		pattern = strings.ToLower(strings.TrimSuffix(pattern, "."))
		if pattern == host {
			return true
		}
		if strings.HasPrefix(pattern, "*.") && strings.HasSuffix(host, pattern[1:]) {
			return true
		}
	}
	return false
}

type egressState struct {
	cfg        Config
	allow      []string
	deniedNets []*net.IPNet
	inject     []string
	direct     *http.Client
	viaProxy   bool
}

func (s *egressState) ipDenied(ip net.IP) bool {
	for _, network := range s.deniedNets {
		if network.Contains(ip) {
			return true
		}
	}
	return false
}

// targetDenied checks a literal IP and, for a hostname, every DNS answer.
// Cloud metadata, employee ranges, and production ranges never get through.
func (s *egressState) targetDenied(ctx context.Context, host string) bool {
	if ip := net.ParseIP(host); ip != nil {
		return s.ipDenied(ip)
	}
	lookupCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	ips, err := net.DefaultResolver.LookupIPAddr(lookupCtx, host)
	if err != nil {
		// Fail closed: an unresolvable host is never tunnelled blindly.
		return true
	}
	for _, addr := range ips {
		if s.ipDenied(addr.IP) {
			return true
		}
	}
	return false
}

func (s *egressState) decision(ctx context.Context, host string) (string, bool) {
	if !matchDomain(host, s.allow) {
		return "domain not in allowlist", false
	}
	if s.targetDenied(ctx, host) {
		return "destination in denied CIDR", false
	}
	return "allowed", true
}

func (s *egressState) audit(ctx context.Context, host, decision string, allowed bool) {
	attrs := map[string]any{"host": host, "decision": decision, "allowed": allowed}
	EmitEvent(s.cfg, "egress.decision", attrs)
	Audit(ctx, s.cfg, "egress.decision", attrs)
}

// RunEgress is the default-deny egress boundary. It is the only container on
// the internet-capable network. For absolute-form HTTP requests it injects a
// short-lived credential vended by secrets-broker. CONNECT tunnels are
// domain-gated; header injection for HTTPS would require TLS interception with
// a dev CA, which is a documented production upgrade, not a dev default.
func RunEgress(cfg Config) error {
	allow, err := readList(cfg.AllowlistFile)
	if err != nil {
		return fmt.Errorf("read allowlist: %w", err)
	}
	denied, err := readList(cfg.DenyCIDRsFile)
	if err != nil {
		return fmt.Errorf("read denied CIDRs: %w", err)
	}
	nets, err := parseCIDRs(denied)
	if err != nil {
		return err
	}
	inject, err := readList(cfg.InjectFile)
	if err != nil {
		return fmt.Errorf("read inject hosts: %w", err)
	}
	// A lab host may need an upstream HTTP proxy for public providers. Set
	// HARNESS_UPSTREAM_PROXY to a URL such as http://host.docker.internal:7890.
	proxy := http.ProxyFromEnvironment
	upstreamProxy := Env("HARNESS_UPSTREAM_PROXY", "")
	if upstreamProxy != "" {
		if parsed, err := url.Parse(upstreamProxy); err == nil {
			proxy = http.ProxyURL(parsed)
		}
	}
	state := &egressState{
		cfg: cfg, allow: allow, deniedNets: nets, inject: inject,
		viaProxy: upstreamProxy != "",
		direct: &http.Client{
			Transport: &http.Transport{
				DialContext: (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
				Proxy:       proxy,
			},
			Timeout: 30 * time.Second,
			// Never follow a redirect out of the allowlist.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
	addr := Env("HARNESS_PROXY_ADDR", ":3128")

	return Run(addr, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" && !r.URL.IsAbs() {
			WriteJSON(w, http.StatusOK, map[string]string{"status": "ok"})
			return
		}
		if MTLSEnabled() && PeerSPIFFE(r) == "" {
			http.Error(w, "workload SVID required", http.StatusUnauthorized)
			return
		}
		if r.Method == http.MethodConnect {
			state.handleConnect(w, r)
			return
		}
		state.handleForward(w, r)
	}))
}

// handleConnect terminates TLS on behalf of the allowlisted host, injects a
// short-lived credential when the host is configured for injection, and
// forwards the plaintext request to the real upstream. This is the dev CA
// interception path; the client trusts the workload root, so the leaf is
// accepted by the SVID verifier.
// injectAuthorization returns the exact Authorization header for an
// allowlisted provider. Hosts outside inject_credentials_for get an empty
// value and keep whatever header the caller sent.
func (s *egressState) injectAuthorization(ctx context.Context, host string) (string, error) {
	if !matchDomain(host, s.inject) {
		return "", nil
	}
	var out struct {
		Authorization string `json:"authorization"`
	}
	endpoint := s.cfg.SecretsURL + "/v1/inject?audience=" + url.QueryEscape(host)
	if err := GetJSON(ctx, NewClient(), s.cfg.ServiceToken, endpoint, &out); err != nil {
		return "", err
	}
	if out.Authorization == "" {
		return "", errors.New("empty authorization from credential broker")
	}
	return out.Authorization, nil
}

func (s *egressState) handleConnect(w http.ResponseWriter, r *http.Request) {
	host, _, err := net.SplitHostPort(r.Host)
	if err != nil {
		host = r.Host
	}
	reason, ok := s.decision(r.Context(), host)
	s.audit(r.Context(), host, reason, ok)
	if !ok {
		http.Error(w, "egress denied: "+reason, http.StatusForbidden)
		return
	}
	var bundle svidBundle
	if err := PostJSON(r.Context(), NewClient(), s.cfg.ServiceToken,
		s.cfg.IdentityURL+"/v1/issue-host-cert", map[string]any{"host": host}, &bundle); err != nil {
		http.Error(w, "host certificate unavailable: "+err.Error(), http.StatusBadGateway)
		return
	}
	pair, err := tls.X509KeyPair([]byte(bundle.CertPEM), []byte(bundle.KeyPEM))
	if err != nil {
		http.Error(w, "invalid host certificate", http.StatusInternalServerError)
		return
	}
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "hijacking unsupported", http.StatusInternalServerError)
		return
	}
	client, _, err := hijacker.Hijack()
	if err != nil {
		return
	}
	defer client.Close()
	_, _ = client.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))

	inner := tls.Server(client, &tls.Config{
		Certificates: []tls.Certificate{pair},
		MinVersion:   tls.VersionTLS12,
	})
	if err := inner.HandshakeContext(r.Context()); err != nil {
		return
	}
	reader := bufio.NewReader(inner)
	writer := bufio.NewWriter(inner)
	for {
		plainReq, err := http.ReadRequest(reader)
		if err != nil {
			return
		}
		value, err := s.injectAuthorization(r.Context(), host)
		if err != nil {
			_, _ = writer.WriteString("HTTP/1.1 502 Bad Gateway\r\nContent-Length: 0\r\n\r\n")
			_ = writer.Flush()
			return
		}
		if value != "" {
			plainReq.Header.Set("Authorization", value)
			EmitEvent(s.cfg, "egress.credential_injected", map[string]any{"host": host})
		}
		if err := s.relayPlaintext(r.Context(), host, plainReq, writer); err != nil {
			_, _ = writer.WriteString("HTTP/1.1 502 Bad Gateway\r\nContent-Length: 0\r\n\r\n")
			_ = writer.Flush()
			return
		}
		_ = writer.Flush()
		if plainReq.Close {
			return
		}
	}
}

// relayPlaintext sends one intercepted request to the upstream and writes the
// response back. mock-upstream is a local plaintext fixture; other hosts get
// a real TLS client that trusts the system roots plus the workload root.
func (s *egressState) relayPlaintext(ctx context.Context, host string, req *http.Request, out io.Writer) error {
	// When a lab host needs an upstream proxy, hand the decrypted request to
	// the proxy-aware client. The proxy performs CONNECT and TLS to the real
	// provider; the egress gateway still owns the allowlist decision and the
	// credential injection.
	if s.viaProxy && host != "mock-upstream" {
		outReq := req.Clone(ctx)
		outReq.RequestURI = ""
		outReq.URL.Scheme = "https"
		outReq.URL.Host = host
		outReq.Host = host
		outReq.Header.Del("Proxy-Connection")
		outReq.Header.Del("Proxy-Authorization")
		resp, err := s.direct.Do(outReq)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		return resp.Write(out)
	}
	target := net.JoinHostPort(host, "443")
	if host == "mock-upstream" {
		target = "mock-upstream:443"
	}
	conn, err := net.DialTimeout("tcp", target, 5*time.Second)
	if err != nil {
		return err
	}
	defer conn.Close()
	if host != "mock-upstream" {
		roots, err := x509.SystemCertPool()
		if err != nil || roots == nil {
			roots = x509.NewCertPool()
		}
		tlsConn := tls.Client(conn, &tls.Config{
			ServerName: host, RootCAs: roots, MinVersion: tls.VersionTLS12,
		})
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			return err
		}
		conn = tlsConn
	}
	req.RequestURI = ""
	req.Host = host
	req.Header.Del("Proxy-Connection")
	req.Header.Del("Proxy-Authorization")
	if err := req.Write(conn); err != nil {
		return err
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return resp.Write(out)
}

func (s *egressState) handleForward(w http.ResponseWriter, r *http.Request) {
	if !r.URL.IsAbs() {
		http.Error(w, "proxy requests must use an absolute URL", http.StatusBadRequest)
		return
	}
	if !MTLSEnabled() && subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Service-Token")), []byte(s.cfg.ServiceToken)) != 1 {
		http.Error(w, "invalid service token", http.StatusUnauthorized)
		return
	}
	host := r.URL.Hostname()
	reason, ok := s.decision(r.Context(), host)
	s.audit(r.Context(), host, reason, ok)
	if !ok {
		http.Error(w, "egress denied: "+reason, http.StatusForbidden)
		return
	}

	outReq := r.Clone(r.Context())
	outReq.RequestURI = ""
	outReq.Header.Del("Proxy-Authorization")
	outReq.Header.Del("Proxy-Connection")
	outReq.Header.Del("X-Service-Token")

	value, err := s.injectAuthorization(r.Context(), host)
	if err != nil {
		http.Error(w, "credential broker unavailable", http.StatusBadGateway)
		return
	}
	if value != "" {
		outReq.Header.Set("Authorization", value)
	}

	resp, err := s.direct.Do(outReq)
	if err != nil {
		http.Error(w, "upstream unreachable", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	for key, values := range resp.Header {
		for _, value := range values {
			w.Header().Add(key, value)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, io.LimitReader(resp.Body, 4<<20))
}
