package settings

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestPortCollectionIntervalChoicesAndLegacyFallback(t *testing.T) {
	if DefaultCollectIntervalSecs != 300 {
		t.Fatal("default collection interval must remain five minutes")
	}
	for _, v := range []uint32{5, 10, 30, 60, 300, 600} {
		if err := ValidateCollectIntervalSecs(v); err != nil {
			t.Fatalf("supported interval %d rejected: %v", v, err)
		}
	}
	for _, v := range []uint32{0, 1, 7, 51, 61, 299, 301, 601, 3600} {
		if err := ValidateCollectIntervalSecs(v); err == nil || !strings.Contains(err.Error(), fmt.Sprint(v)) || !strings.Contains(err.Error(), "5 / 10 / 30 / 60 / 300 / 600") {
			t.Fatalf("unsupported interval %d did not produce actionable error: %v", v, err)
		}
	}
	path := filepath.Join(testutil.RecycledTempDir(t), "settings.toml")
	for _, c := range []struct {
		body string
		raw  uint32
		want uint32
		warn bool
	}{{"price_auto_sync = false\n", 0, 300, false}, {"collect_interval_secs = 45\n", 45, 300, true}, {"collect_interval_secs = 30\n", 30, 30, false}} {
		if err := os.WriteFile(path, []byte(c.body), 0o600); err != nil {
			t.Fatal(err)
		}
		s, err := Load(path)
		if err != nil || (s.CollectIntervalSecs == nil) != (c.raw == 0) || c.raw != 0 && *s.CollectIntervalSecs != c.raw {
			t.Fatalf("existing settings did not preserve raw field: %+v %v", s, err)
		}
		if v, warn := ResolveCollectIntervalSecs(s.CollectIntervalSecs); v != c.want || warn != c.warn {
			t.Fatalf("resolve %q = %d warn %v, expected %d %v", c.body, v, warn, c.want, c.warn)
		}
	}
}
