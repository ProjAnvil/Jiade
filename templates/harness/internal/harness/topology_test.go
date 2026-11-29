package harness

import (
	"io"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestPolicyIsPairwiseAndDefaultDeny(t *testing.T) {
	p, err := LoadPolicy("../..")
	if err != nil {
		t.Fatalf("LoadPolicy: %v", err)
	}
	if p.Default != "deny" {
		t.Fatalf("default = %q, want deny", p.Default)
	}
	networks := expectedNetworks(p)
	members := map[string]map[string]bool{}
	for name := range networks {
		members[name] = map[string]bool{}
	}
	add := func(name, network string) { members[network][name] = true }
	for _, s := range p.Segments {
		for _, m := range s.Members {
			add(m, s.Name)
		}
	}
	for _, f := range p.Flows {
		add(f.From, f.Network)
		add(f.To, f.Network)
	}
	for name, set := range members {
		if len(set) > 2 {
			t.Fatalf("network %q has %d members; a shared network would create a full mesh", name, len(set))
		}
	}
	if len(networks) != len(p.Flows)+len(p.Segments) {
		t.Fatalf("network count = %d, want %d", len(networks), len(p.Flows)+len(p.Segments))
	}
}

func TestGeneratedKubernetesPoliciesParse(t *testing.T) {
	p, err := LoadPolicy("../..")
	if err != nil {
		t.Fatalf("LoadPolicy: %v", err)
	}
	generated := GeneratedFiles(p)["deploy/k8s/networkpolicy.yaml"]
	if !strings.Contains(generated, "kind: NetworkPolicy") {
		t.Fatal("generated manifest has no NetworkPolicy objects")
	}
	dec := yaml.NewDecoder(strings.NewReader(generated))
	count := 0
	for {
		var doc map[string]any
		err := dec.Decode(&doc)
		if err != nil {
			if err == io.EOF {
				break
			}
			t.Fatalf("decode generated YAML: %v", err)
		}
		if len(doc) == 0 {
			continue
		}
		if doc["kind"] != "NetworkPolicy" {
			t.Fatalf("document kind = %v", doc["kind"])
		}
		count++
	}
	if count != len(p.Workloads)+1 {
		t.Fatalf("NetworkPolicy documents = %d, want %d", count, len(p.Workloads)+1)
	}
}

func TestGeneratedCiliumPoliciesParse(t *testing.T) {
	p, err := LoadPolicy("../..")
	if err != nil {
		t.Fatalf("LoadPolicy: %v", err)
	}
	generated := GeneratedFiles(p)["deploy/k8s/ciliumnetworkpolicy.yaml"]
	dec := yaml.NewDecoder(strings.NewReader(generated))
	count := 0
	for {
		var doc map[string]any
		err := dec.Decode(&doc)
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("decode Cilium YAML: %v", err)
		}
		if len(doc) == 0 {
			continue
		}
		if doc["kind"] != "CiliumNetworkPolicy" {
			t.Fatalf("document kind = %v", doc["kind"])
		}
		count++
	}
	if count != len(p.Workloads) {
		t.Fatalf("CiliumNetworkPolicy documents = %d, want %d", count, len(p.Workloads))
	}
}

func TestComposeMatchesPolicy(t *testing.T) {
	if err := Verify("../.."); err != nil {
		t.Fatal(err)
	}
}
