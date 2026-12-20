package netproxy

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestWindowsPACRoutesByDestination(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-ns-proxy-autoconfig")
		fmt.Fprint(w, `function FindProxyForURL(url,host){ if(host=="models.dev"){return "PROXY 127.0.0.1:8991";}return "DIRECT";}`)
	}))
	defer srv.Close()
	u, err := windows.UTF16PtrFromString(srv.URL + "/proxy.pac")
	if err != nil {
		t.Fatal(err)
	}
	for _, host := range []string{"models.dev", "openrouter.ai"} {
		target, _ := url.Parse("https://" + host + "/catalog")
		result, err := automaticProxy(t.Context(), target, userConfig{script: u})
		if err != nil {
			t.Fatal(err)
		}
		if host == "models.dev" && (result == nil || result.Host != "127.0.0.1:8991") {
			t.Fatal("missing PAC route", result)
		}
		if host == "openrouter.ai" && result != nil {
			t.Fatal("missing direct PAC route", result)
		}
	}
}

func TestWindowsPACPreservesProxyScheme(t *testing.T) {
	target, _ := url.Parse("https://models.dev/catalog")
	for _, tc := range []struct{ directive, want string }{
		{"SOCKS5 127.0.0.1:8991", "socks5://127.0.0.1:8991"},
		{"SOCKS 127.0.0.1:8991", "socks5://127.0.0.1:8991"},
		{"SOCKS5 127.0.0.1:8991; DIRECT", "socks5://127.0.0.1:8991"},
		{"SOCKS5 5proxy.example:1080", "socks5://5proxy.example:1080"},
		{"  socks5 5proxy.example:1080;DIRECT", "socks5://5proxy.example:1080"},
		{"DIRECT; SOCKS5 127.0.0.1:8991", ""},
		{"HTTPS 127.0.0.1:8991", "https://127.0.0.1:8991"},
		{"PROXY 127.0.0.1:8991; DIRECT", "http://127.0.0.1:8991"},
		{"DIRECT; PROXY 127.0.0.1:8991", ""},
		{"DIRECT", ""},
	} {
		t.Run(tc.directive, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/x-ns-proxy-autoconfig")
				fmt.Fprintf(w, "function FindProxyForURL(url,host){return %q;}", tc.directive)
			}))
			defer srv.Close()
			script, err := windows.UTF16PtrFromString(srv.URL + "/proxy.pac")
			if err != nil {
				t.Fatal(err)
			}
			result, err := automaticProxy(t.Context(), target, userConfig{script: script})
			got := ""
			if result != nil {
				got = result.String()
			}
			if err != nil || got != tc.want {
				t.Errorf("got %q, %v, want %q", got, err, tc.want)
			}
		})
	}
}

func TestWindowsPACDynamicSOCKS5(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-ns-proxy-autoconfig")
		fmt.Fprint(w, `function FindProxyForURL(url,host){
			if(host=="models.dev")return "  socks"+5+" 5proxy.example:1080; DIRECT";
			return "PROXY socks5.example:8000";
		}// trailing comment`)
	}))
	defer srv.Close()
	script, err := windows.UTF16PtrFromString(srv.URL + "/dynamic.pac")
	if err != nil {
		t.Fatal(err)
	}
	for host, want := range map[string]string{
		"models.dev":    "socks5://5proxy.example:1080",
		"openrouter.ai": "http://socks5.example:8000",
	} {
		target, _ := url.Parse("https://" + host + "/catalog")
		got, err := automaticProxy(t.Context(), target, userConfig{script: script})
		if err != nil || got == nil || got.String() != want {
			t.Errorf("%s: got %v, %v, want %s", host, got, err, want)
		}
	}
}

func TestWindowsPACDownloadFailures(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/large":
			w.(http.Flusher).Flush()
			fmt.Fprint(w, strings.Repeat(" ", 1<<20))
		case "/truncated":
			fmt.Fprint(w, "function FindProxyForURL(){return 'DIRECT';}\x00")
		case "/redirect":
			http.Redirect(w, r, "http://secret@"+r.Host+"/private", http.StatusFound)
		case "/private":
			t.Error("PAC credentials must not be used")
		default:
			http.Error(w, "private server error", http.StatusForbidden)
		}
	}))
	defer srv.Close()
	target, _ := url.Parse("https://models.dev/catalog")
	for _, source := range []string{srv.URL + "/large", srv.URL + "/truncated", srv.URL + "/redirect",
		srv.URL + "/denied", "http://secret@" + srv.Listener.Addr().String() + "/private", "file:///private.pac"} {
		script, err := windows.UTF16PtrFromString(source)
		if err != nil {
			t.Fatal(err)
		}
		got, err := automaticProxy(t.Context(), target, userConfig{script: script})
		if got != nil || err != ErrSystem {
			t.Errorf("expected a redacted PAC failure, got %v, %v", got, err)
		}
	}
}

func TestWindowsPACAdapterLifetime(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `function FindProxyForURL(){return "DIRECT";}`)
	}))
	defer srv.Close()
	script, closeScript, err := preparePAC(t.Context(), srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer closeScript()
	u, err := url.Parse(windows.UTF16PtrToString(script))
	if err != nil || u.Hostname() != "127.0.0.1" {
		t.Fatal("expected a loopback-only adapter")
	}
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 3 * time.Second}
	for _, path := range []string{"/", "/guess.pac", u.Path} {
		resp, err := client.Get("http://" + u.Host + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if (resp.StatusCode == http.StatusOK) != (path == u.Path) {
			t.Errorf("unexpected PAC response status %d", resp.StatusCode)
		}
	}
	closeScript()
	if resp, err := client.Get(u.String()); err == nil {
		resp.Body.Close()
		t.Fatal("PAC listener still active after resolution")
	}
}

func TestWindowsPACCancelLookup(t *testing.T) {
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-release
		w.Header().Set("Content-Type", "application/x-ns-proxy-autoconfig")
		fmt.Fprint(w, `function FindProxyForURL(url,host){return "DIRECT";}`)
	}))
	defer srv.Close()
	defer close(release)
	script, err := windows.UTF16PtrFromString(srv.URL + "/slow.pac")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		target, _ := url.Parse("https://models.dev/catalog")
		_, err := automaticProxy(ctx, target, userConfig{script: script})
		result <- err
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("PAC download did not start")
	}
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("PAC download ignored cancellation")
	}
}
