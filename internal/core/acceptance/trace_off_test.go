//go:build !acceptance

package acceptance

import "testing"

func TestReleaseBuildIgnoresAcceptanceTrace(t *testing.T) {
	t.Setenv("TOKENSCOPE_ACCEPTANCE_PRICING_BASE", "deliberately invalid")
	if err := BootstrapTrace(Config{}); err != nil {
		t.Fatal(err)
	}
	if err := Record("business_ready", nil); err != nil {
		t.Fatal(err)
	}
	if err := RecordPath("path", "\x00", nil); err != nil {
		t.Fatal(err)
	}
	if err := ConsentSaved("\x00"); err != nil {
		t.Fatal(err)
	}
	if got, err := RecordOpener("\x00"); err != nil || got {
		t.Fatalf("production opener = (%t, %v)", got, err)
	}
	const fallback = "https://unused.invalid/api"
	if got, err := PricingURL(fallback, "/unused"); err != nil || got != fallback {
		t.Fatalf("production pricing = (%q, %v)", got, err)
	}
}
