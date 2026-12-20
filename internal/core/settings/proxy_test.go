package settings_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ywltby/tokenscope/internal/core/netproxy"
	"github.com/ywltby/tokenscope/internal/core/settings"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestProxySettingsRoundTripAndRepair(t *testing.T) {
	p := filepath.Join(testutil.RecycledTempDir(t), "settings.toml")
	writeSettingsFixture(t, p, "price_auto_sync = false\n")
	read := func(want netproxy.Config) {
		t.Helper()
		s, err := settings.Load(p)
		if err != nil || s.Proxy != want || s.PriceAutoSync {
			t.Fatalf("proxy=%+v err=%v auto=%v", s.Proxy, err, s.PriceAutoSync)
		}
	}
	save := func(v netproxy.Config) error {
		return settings.Update(p, func(s *settings.Settings) error { s.Proxy = v; return nil })
	}
	read(netproxy.Config{Mode: netproxy.System})
	manual := netproxy.Config{Mode: netproxy.Manual, Address: "socks5://localhost:1080"}
	if err := save(manual); err != nil {
		t.Fatal(err)
	}
	read(manual)
	if err := save(netproxy.Config{Mode: netproxy.Manual, Address: "http://user:private@localhost:8899"}); !errors.Is(err, netproxy.ErrInvalid) {
		t.Fatal(err)
	}
	read(manual)
	if err := save(netproxy.Config{Mode: netproxy.Direct, Address: manual.Address}); err != nil {
		t.Fatal(err)
	}
	read(netproxy.Config{Mode: netproxy.Direct})
	data, err := os.ReadFile(p)
	if err != nil || strings.Contains(string(data), manual.Address) || strings.Contains(string(data), "private") {
		t.Fatalf("unexpected address left on disk: %v", err)
	}
	for _, bad := range []string{"proxy_mode = 'manual'\nproxy_address = 'http://user:private@localhost:8899'", "proxy_mode = 'wrong'", "proxy_mode = 42"} {
		writeSettingsFixture(t, p, "price_auto_sync = false\n"+bad+"\n")
		read(netproxy.Config{Mode: "invalid"})
		if err := save(netproxy.Config{Mode: netproxy.System}); err != nil {
			t.Fatal(err)
		}
		read(netproxy.Config{Mode: netproxy.System})
	}
}
