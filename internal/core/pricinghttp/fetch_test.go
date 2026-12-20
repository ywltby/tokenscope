package pricinghttp

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestAcceptanceRedirectsStayOnExactOrigin(t *testing.T) {
	var forbiddenHits atomic.Int32
	forbidden := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		forbiddenHits.Add(1)
		_, _ = w.Write([]byte("off-origin"))
	}))
	defer forbidden.Close()
	allowed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("User-Agent") != "tokenscope" {
			t.Errorf("User-Agent = %q", r.Header.Get("User-Agent"))
		}
		switch r.URL.Path {
		case "/":
			http.Redirect(w, r, "/fixture", http.StatusFound)
		case "/wrong-port":
			http.Redirect(w, r, forbidden.URL, http.StatusFound)
		case "/wrong-scheme":
			http.Redirect(w, r, "https://"+r.Host+"/fixture", http.StatusFound)
		case "/wrong-host":
			http.Redirect(w, r, "http://"+strings.Replace(r.Host, "127.0.0.1", "localhost", 1)+"/fixture", http.StatusFound)
		case "/implicit-port":
			http.Redirect(w, r, "http://127.0.0.1/fixture", http.StatusFound)
		case "/fixture":
			_, _ = w.Write([]byte("local fixture"))
		default:
			t.Errorf("unexpected handler path %q", r.URL.Path)
		}
	}))
	defer allowed.Close()
	if data, err := Fetch(context.Background(), allowed.URL, time.Second, true); err != nil || string(data) != "local fixture" {
		t.Fatalf("same-origin redirect = %q %v", data, err)
	}
	for _, path := range []string{"/wrong-port", "/wrong-scheme", "/wrong-host", "/implicit-port"} {
		if _, err := Fetch(context.Background(), allowed.URL+path, time.Second, true); !errors.Is(err, ErrAcceptanceOrigin) {
			t.Errorf("redirect outside %s not rejected: %v", path, err)
		}
	}
	if n := forbiddenHits.Load(); n != 0 {
		t.Fatalf("%d unauthorized requests reached the second server", n)
	}
	client, err := newClient(context.Background(), allowed.URL, time.Second, true)
	transport, ok := client.Transport.(*http.Transport)
	if err != nil || !ok || transport.Proxy != nil {
		t.Errorf("acceptance HTTP must never contact a proxy: %v", err)
	}
}

func TestRedirectHopAndBodySizeBoundaries(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/limit":
			_, _ = w.Write([]byte(strings.Repeat("x", 10<<20)))
		case "/over":
			_, _ = w.Write([]byte(strings.Repeat("x", (10<<20)+1)))
		default:
			left, err := strconv.Atoi(strings.TrimPrefix(r.URL.Path, "/"))
			if err != nil {
				t.Error(err)
			}
			requests.Add(1)
			if left == 0 {
				_, _ = w.Write([]byte("done"))
				return
			}
			http.Redirect(w, r, fmt.Sprintf("/%d", left-1), http.StatusFound)
		}
	}))
	defer server.Close()
	got, err := Fetch(context.Background(), server.URL+"/10", 5*time.Second, true)
	if err != nil || string(got) != "done" || requests.Load() != 11 {
		t.Fatalf("ten redirects should succeed, requests=%d, result %q/%v", requests.Load(), got, err)
	}
	requests.Store(0)
	if _, err := Fetch(context.Background(), server.URL+"/11", 5*time.Second, true); !errors.Is(err, ErrTooManyRedirects) || requests.Load() != 11 {
		t.Fatalf("eleventh redirect should not be sent, requests=%d, error %v", requests.Load(), err)
	}
	if got, err := Fetch(context.Background(), server.URL+"/limit", 5*time.Second, true); err != nil || len(got) != 10<<20 {
		t.Fatalf("exact decoded limit failed: %d bytes, %v", len(got), err)
	}
	if _, err := Fetch(context.Background(), server.URL+"/over", 5*time.Second, true); !errors.Is(err, ErrBodyTooLarge) {
		t.Errorf("one byte over the limit accepted: %v", err)
	}
}

func TestSnapshotTimestampUsesJiffZoneAnnotations(t *testing.T) {
	now := time.Date(2026, 12, 3, 4, 0, 0, 123000000, time.UTC)
	for _, tc := range []struct {
		loc   *time.Location
		label string
		want  string
	}{
		{time.UTC, "local", "2026-12-03T04:00:00.123Z[Etc/Unknown]"},
		{time.UTC, "UTC", "2026-12-03T04:00:00.123+00:00[UTC]"},
		{time.FixedZone("named-test", 8*3600), "Asia/Shanghai", "2026-12-03T12:00:00.123+08:00[Asia/Shanghai]"},
		{time.FixedZone("posix-test", -5*3600-31), "local", "2026-12-02T22:59:29.123-05:01[-05:01]"},
	} {
		if got := formatSnapshotTimestamp(now, tc.loc, tc.label); got != tc.want {
			t.Errorf("%q: %s, want %s", tc.label, got, tc.want)
		}
	}
}
