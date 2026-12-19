package netproxy

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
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
