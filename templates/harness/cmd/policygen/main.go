// Command policygen renders the network-policy-derived artifacts and verifies
// that compose.yaml still implements policy/network-policy.yaml.
package main

import (
	"flag"
	"fmt"
	"log"
	"os"

	"harness/internal/harness"
)

func main() {
	root := flag.String("root", ".", "template root directory")
	generate := flag.Bool("generate", false, "write derived artifacts")
	check := flag.Bool("check", false, "verify compose.yaml and derived artifacts")
	flag.Parse()

	if *generate == *check {
		log.Fatal("usage: policygen -generate | -check [-root DIR]")
	}
	if *generate {
		if err := harness.Generate(*root); err != nil {
			log.Fatal(err)
		}
		return
	}
	if err := harness.Verify(*root); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	summary, err := harness.PolicySummary(*root)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("network policy OK: %s\n", summary)
}
