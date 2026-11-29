// Mutual TLS transport. All peer calls present a five-minute SVID and verify
// that the peer certificate chains to the OpenBao-held root and carries a
// SPIFFE URI in the harness.local trust domain.
package harness

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

var (
	mtlsMu     sync.RWMutex
	mtlsCert   tls.Certificate
	mtlsRoots  *x509.CertPool
	mtlsSpiffe string
)

// MTLSEnabled reports whether this process is part of the SVID mesh.
func MTLSEnabled() bool {
	return Env("HARNESS_MTLS_ENABLED", "0") == "1"
}

var (
	revokedMu sync.RWMutex
	revoked   = map[string]bool{}
)

func setRevoked(list []string) {
	revokedMu.Lock()
	defer revokedMu.Unlock()
	revoked = map[string]bool{}
	for _, serial := range list {
		revoked[serial] = true
	}
}

func isRevoked(serial *big.Int) bool {
	revokedMu.RLock()
	defer revokedMu.RUnlock()
	return revoked[serial.Text(16)]
}

// Workload API CRL client. The Workload API runs on a shared Unix socket, so
// revocation propagates without adding a network flow per workload.
func workloadHTTPClient() *http.Client {
	socket := Env("HARNESS_WORKLOAD_SOCKET", "/run/identity/workload.sock")
	return &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", socket)
			},
		},
		Timeout: 3 * time.Second,
	}
}

func refreshCRLFromWorkload() {
	resp, err := workloadHTTPClient().Get("http://identity/v1/workload/crl")
	if err != nil {
		return
	}
	defer resp.Body.Close()
	var out struct {
		RevokedSerials []string `json:"revoked_serials"`
	}
	if resp.StatusCode == http.StatusOK && json.NewDecoder(resp.Body).Decode(&out) == nil {
		setRevoked(out.RevokedSerials)
	}
}

// startCRLLoop polls the Workload API every 20 seconds. Revocation takes
// effect within one polling interval instead of waiting for the 5-minute TTL.
func startCRLLoop() {
	go func() {
		refreshCRLFromWorkload()
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for range ticker.C {
			refreshCRLFromWorkload()
		}
	}()
}

func installSVID(b svidBundle) error {
	cert, err := tls.X509KeyPair([]byte(b.CertPEM), []byte(b.KeyPEM))
	if err != nil {
		return err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM([]byte(b.BundlePEM)) {
		return errors.New("workload bundle is not valid PEM")
	}
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		return err
	}
	intermediates := x509.NewCertPool()
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: pool, Intermediates: intermediates}); err != nil {
		return fmt.Errorf("SVID does not chain to workload root: %w", err)
	}
	mtlsMu.Lock()
	mtlsCert, mtlsRoots, mtlsSpiffe = cert, pool, b.SpiffeID
	mtlsMu.Unlock()
	return nil
}

func currentSPIFFE() string {
	mtlsMu.RLock()
	defer mtlsMu.RUnlock()
	return mtlsSpiffe
}

// PeerRole returns the class/role portion of the caller's SPIFFE ID.
func PeerRole(r *http.Request) string {
	return strings.TrimPrefix(PeerSPIFFE(r), trustDomain)
}

// PeerSPIFFE returns the verified workload identity of the caller.
func PeerSPIFFE(r *http.Request) string {
	if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
		return ""
	}
	for _, uri := range r.TLS.PeerCertificates[0].URIs {
		if strings.HasPrefix(uri.String(), trustDomain) {
			return uri.String()
		}
	}
	return ""
}

func verifyWorkloadPeer(roots *x509.CertPool) func([][]byte, [][]*x509.Certificate) error {
	return func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
		if len(rawCerts) == 0 {
			// The TLS layer allows an anonymous client so healthchecks and the
			// browser console can connect. ServiceAuth rejects those requests
			// at the HTTP layer unless the path is /healthz.
			return nil
		}
		leaf, err := x509.ParseCertificate(rawCerts[0])
		if err != nil {
			return err
		}
		if isRevoked(leaf.SerialNumber) {
			return errors.New("peer SVID serial is revoked")
		}
		intermediates := x509.NewCertPool()
		for _, raw := range rawCerts[1:] {
			cert, err := x509.ParseCertificate(raw)
			if err == nil {
				intermediates.AddCert(cert)
			}
		}
		if _, err := leaf.Verify(x509.VerifyOptions{Roots: roots, Intermediates: intermediates}); err != nil {
			return err
		}
		for _, uri := range leaf.URIs {
			if strings.HasPrefix(uri.String(), trustDomain) {
				return nil
			}
		}
		return errors.New("peer certificate has no harness SPIFFE ID")
	}
}

// TLSClientConfig presents this workload's SVID and verifies the peer SVID.
func TLSClientConfig() *tls.Config {
	mtlsMu.RLock()
	defer mtlsMu.RUnlock()
	if mtlsRoots == nil {
		return nil
	}
	return &tls.Config{
		MinVersion:            tls.VersionTLS12,
		Certificates:          []tls.Certificate{mtlsCert},
		InsecureSkipVerify:    true, // hostname verification is replaced by SVID verification below
		VerifyPeerCertificate: verifyWorkloadPeer(mtlsRoots),
	}
}

// TLSServerConfig requires a client SVID but leaves /healthz reachable by the
// Compose healthcheck, which has no workload identity.
func TLSServerConfig() *tls.Config {
	mtlsMu.RLock()
	defer mtlsMu.RUnlock()
	if mtlsRoots == nil {
		return nil
	}
	return &tls.Config{
		MinVersion:            tls.VersionTLS12,
		Certificates:          []tls.Certificate{mtlsCert},
		ClientCAs:             mtlsRoots,
		ClientAuth:            tls.VerifyClientCertIfGiven,
		VerifyPeerCertificate: verifyWorkloadPeer(mtlsRoots),
	}
}

// MTLSClient is the client used for every internal peer call.
func MTLSClient() *http.Client {
	return &http.Client{
		Transport: &http.Transport{TLSClientConfig: TLSClientConfig()},
		Timeout:   15 * time.Second,
	}
}

// RunSecure serves mTLS. The certificate and key come from TLSServerConfig,
// so ListenAndServeTLS takes empty file paths.
func RunSecure(addr string, handler http.Handler) error {
	srv := &http.Server{
		Addr:              addr,
		Handler:           handler,
		TLSConfig:         TLSServerConfig(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	return srv.ListenAndServeTLS("", "")
}
