package netproxy

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"golang.org/x/net/http/httpproxy"
)

func TestAddressValidation(t *testing.T) {
	for _, address := range []string{
		"http://127.0.0.1:7897", "https://proxy.local:443/", "socks5://[::1]:1080",
		"http://example.test:1", "http://localhost:65535", "http://例子.测试:3128",
	} {
		if _, err := (Config{Manual, address}).Normalized(); err != nil {
			t.Error(address, err)
		}
	}
	for _, address := range []string{
		"", "localhost:123", "http://host",
		"http://:80", "http://host:0", "https://host:65536",
		"ftp://host:80", "http://one:two@host:80", "http://host:1/path",
		"http://host:80?secret", "socks5://host:80#secret", "http://host:8\\end",
		"http://host:80?", "http://host:80#", "http://host:80/%2f",
		"http://user@host:1080", "http://::1:8000", "http://bad*host:80",
		"http://[invalid]:8080", "http://example..org:80", "http://-bad.example:80",
		"http://[127.0.0.1]:8080", "http://.:8080", "http://999.0.0.1:8080",
	} {
		if _, err := (Config{Manual, address}).Normalized(); err != ErrInvalid {
			t.Errorf("accepted %q", address)
		}
	}
}

func TestRoutePrecedence(t *testing.T) {
	for _, tc := range []struct{ mode, dest, https, no, want string }{
		{"", "https://models.dev", "", "", "system:80"},
		{System, "https://models.dev", "host:123", "", "host:123"},
		{System, "http://models.dev", "https://host:123", "", "plain:80"},
		{System, "https://models.dev", "https://host:123", "models.dev", ""},
		{System, "https://models.dev", "", "models.dev:443", ""},
		{System, "https://openrouter.ai", "", "models.dev", "system:80"},
		{System, "http://127.0.0.1:8123", "", "", ""},
		{Direct, "https://models.dev", "host:123", "", ""},
		{Manual, "https://models.dev", "host:123", "*", "manual:456"},
	} {
		count := 0
		env := &httpproxy.Config{HTTPProxy: "plain:80", HTTPSProxy: tc.https, NoProxy: tc.no}
		r, err := route(Config{tc.mode, "http://manual:456"}, env, func(context.Context, *url.URL) (*url.URL, error) {
			count++
			return url.Parse("http://system:80")
		})
		if err != nil {
			t.Fatal(err)
		}
		req, _ := http.NewRequest(http.MethodGet, tc.dest, nil)
		var got string
		if r != nil {
			u, err := r(req)
			if err != nil {
				t.Fatal(err)
			}
			if u != nil {
				got = u.Host
			}
		}
		if got != tc.want || (count > 0) != (tc.want == "system:80") {
			t.Errorf("%+v: got %s (%d calls)", tc, got, count)
		}
	}
}

func TestSystemProxyAssignments(t *testing.T) {
	for _, tc := range []struct{ target, list, bypass, want string }{
		{"https://models.dev", "localhost:9000", "", "http://localhost:9000"},
		{"https://models.dev", "http=one:1;https=two:2", "", "http://two:2"},
		{"https://models.dev", "http=one:1", "", ""},
		{"https://models.dev", "socks=127.0.0.1:8991", "", "socks5://127.0.0.1:8991"},
		{"https://models.dev", "SOCKS5=127.0.0.1:8991", "", "socks5://127.0.0.1:8991"},
		{"https://models.dev", "http=one:1;socks=two:2", "", "socks5://two:2"},
		{"https://models.dev", "socks=two:2;https=three:3", "", "http://three:3"},
		{"https://models.dev", "socks=two:2", "models.dev", ""},
		{"https://openrouter.ai", "https=https://proxy:8443", "<local>;*.example.com", "https://proxy:8443"},
		{"https://a.example.com", "proxy:8443", "<local>;*.example.com", ""},
		{"https://models.dev", "proxy:8443", "models.dev:443", ""},
		{"http://intranet", "proxy:8443", "<local>", ""},
		{"https://models.dev", "proxy:8443;other:8888", "", "http://proxy:8443"},
	} {
		target, _ := url.Parse(tc.target)
		u, err := windowsRoute(target, tc.list, tc.bypass)
		if err != nil {
			t.Fatal(err)
		}
		var got string
		if u != nil {
			got = u.String()
		}
		if got != tc.want {
			t.Errorf("%+v got %s", tc, got)
		}
	}
}

func TestEnvironmentHintsAndErrorsHideValues(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://private.example:7897")
	t.Setenv("HTTPS_PROXY", "http://private:secret@host:invalid")
	t.Setenv("NO_PROXY", "internal.example")
	names := EnvironmentNames()
	for _, name := range []string{"HTTPS_PROXY", "HTTP_PROXY", "NO_PROXY"} {
		if !slices.Contains(names, name) {
			t.Fatal(names)
		}
	}
	if strings.Contains(strings.Join(names, ","), "private") {
		t.Fatal("proxy leaked")
	}
	r, err := New(Config{})
	if err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest("GET", "https://models.dev", nil)
	if _, err = r(req); !errors.Is(err, ErrEnvironment) {
		t.Fatal(err)
	}
	if _, err := New(Config{Mode: "mystery"}); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
}
