//go:build acceptance

package main

import (
	"fmt"
	"os"
)

// Opt-in, process-local controls for a checked acceptance launch. The zoom is
// a MyGo content zoom, not a purported change to Windows monitor settings.
func readDesktopProbe() (p desktopProbe, err error) {
	switch z := os.Getenv("TOKENSCOPE_ACCEPTANCE_ZOOM"); z {
	case "":
	case "1.5":
		p.zoom = 1.5
	case "2", "2.0":
		p.zoom = 2
	default:
		return p, fmt.Errorf("unsupported native acceptance zoom %q", z)
	}
	p.firstConsentStalled = os.Getenv("TOKENSCOPE_ACCEPTANCE_BOOT_STALL") == "1"
	p.edges = os.Getenv("TOKENSCOPE_ACCEPTANCE_TEST_CASE") == "popover-edges"
	return p, nil
}
