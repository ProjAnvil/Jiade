// Command seed is the `jiade seed` entrypoint for the harness template.
// There is no fixture database to populate: the deterministic fixture is the
// network policy itself, so seeding verifies that the generated project has
// not drifted from its declared topology.
package main

import (
	"flag"
	"fmt"
	"log"
	"os"

	"harness/internal/harness"
)

func main() {
	scale := flag.String("scale", "dev", "seed scale (dev only; accepted for jiade compatibility)")
	reset := flag.Bool("reset", false, "ignored; there is no state to reset")
	flag.Parse()
	_ = scale
	_ = reset

	if err := harness.Verify("."); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	summary, err := harness.PolicySummary(".")
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("harness topology seeded: %s\n", summary)
}
