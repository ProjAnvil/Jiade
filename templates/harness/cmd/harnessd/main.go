// Command harnessd is the single binary behind every Go container in the
// harness stack. The subcommand selects the role; the network policy in
// policy/network-policy.yaml decides which roles can reach each other.
package main

import (
	"fmt"
	"log"
	"os"

	"harness/internal/harness"
)

func main() {
	log.SetFlags(log.LstdFlags | log.LUTC)
	if len(os.Args) < 2 {
		log.Fatal("usage: harnessd <gateway|brain|session|model-router|policy|artifact|egress|secrets|audit|identity|sandbox-manager|sandbox-unit|telemetry|console>")
	}
	role := os.Args[1]
	cfg := harness.LoadConfig()
	cfg.Role = role
	if role == "healthcheck" {
		if err := harness.RunHealthCheck(); err != nil {
			log.Fatal(err)
		}
		return
	}
	if err := harness.InitWorkloadIdentity(cfg); err != nil {
		log.Fatalf("workload identity: %v", err)
	}
	if _, err := harness.InitStore(cfg); err != nil {
		log.Fatalf("durable store: %v", err)
	}
	var err error
	switch role {
	case "gateway":
		err = harness.RunGateway(cfg)
	case "brain":
		err = harness.RunBrain(cfg)
	case "session":
		err = harness.RunSession(cfg)
	case "model-router":
		err = harness.RunModelRouter(cfg)
	case "policy":
		err = harness.RunPolicy(cfg)
	case "sandbox-manager":
		err = harness.RunSandboxManager(cfg)
	case "sandbox-unit":
		err = harness.RunSandboxUnit(cfg)
	case "artifact":
		err = harness.RunArtifact(cfg)
	case "egress":
		err = harness.RunEgress(cfg)
	case "secrets":
		err = harness.RunSecrets(cfg)
	case "audit":
		err = harness.RunAudit(cfg)
	case "identity":
		err = harness.RunIdentity(cfg)
	case "telemetry":
		err = harness.RunTelemetry(cfg)
	case "console":
		err = harness.RunConsole(cfg)
	case "worm-store":
		err = harness.RunWormStore(cfg)
	case "mcp-server":
		err = harness.RunMCPServer(cfg)
	case "mock-upstream":
		err = harness.RunMockUpstream(cfg)
	case "probe":
		err = harness.RunProbe(cfg)
	case "worm-probe":
		err = harness.RunWormProbe(cfg)
	default:
		err = fmt.Errorf("unknown role %q", role)
	}
	if err != nil {
		log.Fatalf("%s: %v", role, err)
	}
}
