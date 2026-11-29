package harness

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// RunHealthCheck is the Compose health probe. It uses the harness binary so
// no extra packages are needed in the runtime image. TLS verification is
// skipped because the probe runs inside the same container as the server.
// RunProbe checks reachability from this workload to a peer URL. It uses the
// workload SVID, so it doubles as a network-policy reachability probe.
// HARNESS_PROBE_PROXY=1 routes the request through the egress gateway.
func RunProbe(cfg Config) error {
	target := Env("HARNESS_PROBE_URL", "")
	if target == "" {
		return fmt.Errorf("HARNESS_PROBE_URL is required")
	}
	client := NewClient()
	if Env("HARNESS_PROBE_INSECURE", "0") == "1" {
		client = &http.Client{
			Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}},
		}
	}
	if Env("HARNESS_PROBE_PROXY", "0") == "1" {
		proxied, err := ProxiedClient(cfg.EgressURL)
		if err != nil {
			return err
		}
		client = proxied
	}
	client.Timeout = 6 * time.Second
	resp, err := client.Get(target)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 65536))
	if want := Env("HARNESS_PROBE_EXPECT_BODY", ""); want != "" && !strings.Contains(string(body), want) {
		return fmt.Errorf("probe %s body missing %q: %s", target, want, strings.TrimSpace(string(body)))
	}
	expect := Env("HARNESS_PROBE_EXPECT", "2xx")
	if expect == "2xx" {
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return fmt.Errorf("probe %s returned %d, want 2xx", target, resp.StatusCode)
		}
		return nil
	}
	if fmt.Sprint(resp.StatusCode) != expect {
		return fmt.Errorf("probe %s returned %d, want %s", target, resp.StatusCode, expect)
	}
	return nil
}

// RunWormProbe proves the WORM store refuses overwrites. It writes one object
// twice with the same key and requires 201 then 409.
func RunWormProbe(cfg Config) error {
	key := "probe-" + randomID(8)
	url := cfg.WormURL + "/v1/objects/audit/" + key
	client := NewClient()
	for i, want := range []int{http.StatusCreated, http.StatusConflict} {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodPut, url,
			strings.NewReader(`{"probe":true}`))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			return err
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		if resp.StatusCode != want {
			return fmt.Errorf("WORM write %d returned %d, want %d", i+1, resp.StatusCode, want)
		}
	}
	return nil
}

func RunHealthCheck() error {
	target := Env("HARNESS_HEALTH_URL", "https://127.0.0.1:8080/healthz")
	client := &http.Client{
		Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}},
		Timeout:   3 * time.Second,
	}
	resp, err := client.Get(target)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("healthz returned %d", resp.StatusCode)
	}
	return nil
}
