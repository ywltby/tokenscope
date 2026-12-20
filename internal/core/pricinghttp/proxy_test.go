package pricinghttp

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/ywltby/tokenscope/internal/core/netproxy"
)

func TestProxyModesUseIndependentTransports(t *testing.T) {
	var origins, proxies atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { origins.Add(1); fmt.Fprint(w, "origin") }))
	defer origin.Close()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxies.Add(1)
		if r.Method == http.MethodConnect {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		if !r.URL.IsAbs() {
			t.Error("expected proxy request")
		}
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, origin.URL, http.StatusFound)
			return
		}
		fmt.Fprint(w, "proxy")
	}))
	defer proxy.Close()
	t.Setenv("HTTP_PROXY", proxy.URL)
	t.Setenv("HTTPS_PROXY", proxy.URL)
	t.Setenv("NO_PROXY", "")
	direct := WithProxy(t.Context(), netproxy.Config{Mode: netproxy.Direct})
	manual := WithProxy(t.Context(), netproxy.Config{Mode: netproxy.Manual, Address: proxy.URL})
	get := func(ctx context.Context, dest string, acceptance bool, want string) {
		t.Helper()
		body, err := Fetch(ctx, dest, 2*time.Second, acceptance)
		if err != nil || string(body) != want {
			t.Fatalf("want %s, got %q (%v)", want, body, err)
		}
	}
	get(direct, origin.URL, false, "origin")
	get(manual, origin.URL+"/redirect", false, "proxy")
	get(manual, origin.URL, true, "origin")
	get(t.Context(), "http://prices.invalid/catalog", false, "proxy")
	if _, err := Fetch(t.Context(), "https://prices.invalid/catalog", 2*time.Second, false); !errors.Is(err, netproxy.ErrConnection) || strings.Contains(err.Error(), strings.TrimPrefix(proxy.URL, "http://")) {
		t.Fatalf("unexpected CONNECT error: %v", err)
	}
	if proxies.Load() != 4 || origins.Load() != 2 {
		t.Fatal(proxies.Load(), origins.Load())
	}
	proxy.Close()
	if _, err := Fetch(manual, origin.URL, time.Second, false); !errors.Is(err, netproxy.ErrConnection) || strings.Contains(err.Error(), strings.TrimPrefix(proxy.URL, "http://")) {
		t.Fatalf("unexpected error %v", err)
	}
	bad := WithProxy(t.Context(), netproxy.Config{Mode: netproxy.Manual, Address: "invalid"})
	if _, err := Fetch(bad, origin.URL, time.Second, false); !errors.Is(err, netproxy.ErrInvalid) {
		t.Fatal(err)
	}
	if origins.Load() != 2 {
		t.Fatal("unexpected direct fallback")
	}
	get(bad, origin.URL, true, "origin")
}

func TestProxyCancelStopsWaiting(t *testing.T) {
	start := make(chan struct{})
	release := make(chan struct{})
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { close(start); <-release }))
	defer proxy.Close()
	defer close(release)
	ctx, cancel := context.WithCancel(WithProxy(t.Context(), netproxy.Config{Mode: netproxy.Manual, Address: proxy.URL}))
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := Fetch(ctx, "http://prices.invalid/", 10*time.Second, false); done <- err }()
	select {
	case <-start:
	case <-time.After(3 * time.Second):
		t.Fatal("request did not reach proxy")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("late cancellation")
	}
}

// Simulate a TCP read error after the proxy has sent the status and some data.
type brokenProxyConn struct{ net.Conn }

func (c brokenProxyConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if errors.Is(err, io.EOF) {
		err = &net.OpError{Op: "read", Net: "tcp", Addr: &net.TCPAddr{IP: net.IPv4(192, 0, 2, 23), Port: 7897}, Err: errors.New("interrupted")}
	}
	return n, err
}

func TestProxyReadErrorHidesEndpoint(t *testing.T) {
	const dest = "http://prices.invalid/"
	ctx := WithProxy(t.Context(), netproxy.Config{Mode: netproxy.Manual, Address: "http://192.0.2.23:7897"})
	client, err := newClient(ctx, dest, 2*time.Second, false)
	if err != nil {
		t.Fatal(err)
	}
	defer client.CloseIdleConnections()
	client.Transport.(*routedTransport).DialContext = func(context.Context, string, string) (net.Conn, error) {
		reader, writer := net.Pipe()
		go func() {
			defer writer.Close()
			if _, err := http.ReadRequest(bufio.NewReader(writer)); err == nil {
				io.WriteString(writer, "HTTP/1.1 200 OK\r\nContent-Length: 32\r\n\r\npartial")
			}
		}()
		return brokenProxyConn{reader}, nil
	}
	resp, err := client.Get(dest)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	_, err = io.ReadAll(resp.Body)
	if !errors.Is(err, netproxy.ErrConnection) || strings.Contains(err.Error(), "192.0.2.23") {
		t.Errorf("exposed proxy in read error: %v", err)
	}
}

func TestSOCKS5ProxyResolvesPriceHostname(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	done := make(chan error, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			done <- err
			return
		}
		defer c.Close()
		c.SetDeadline(time.Now().Add(3 * time.Second))
		done <- serveSOCKS5Price(c)
	}()
	ctx := WithProxy(t.Context(), netproxy.Config{Mode: netproxy.Manual, Address: "socks5://" + ln.Addr().String()})
	t.Setenv("NO_PROXY", "*")
	got, err := Fetch(ctx, "http://prices.invalid/catalog", 3*time.Second, false)
	ln.Close()
	if serveErr := <-done; serveErr != nil {
		t.Fatal(serveErr)
	}
	if err != nil || string(got) != "test" {
		t.Fatalf("got %q: %v", got, err)
	}
}

// The fixture handles one SOCKS5 connection locally. It never dials the target.
func serveSOCKS5Price(c net.Conn) error {
	// No authentication, then CONNECT by domain name to port 80.
	for _, step := range []struct{ request, response string }{
		{"\x05\x01\x00", "\x05\x00"},
		{"\x05\x01\x00\x03\x0eprices.invalid\x00\x50", "\x05\x00\x00\x01\x7f\x00\x00\x01\x00\x00"},
	} {
		b := make([]byte, len(step.request))
		if _, err := io.ReadFull(c, b); err != nil {
			return err
		}
		if string(b) != step.request {
			return fmt.Errorf("unexpected SOCKS5 request %x", b)
		}
		if _, err := io.WriteString(c, step.response); err != nil {
			return err
		}
	}
	r, err := http.ReadRequest(bufio.NewReader(c))
	if err != nil {
		return err
	}
	if r.Host != "prices.invalid" || r.URL.Path != "/catalog" {
		return fmt.Errorf("wrong destination %s %s", r.Host, r.URL.Path)
	}
	_, err = io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 4\r\n\r\ntest")
	return err
}

func TestHTTPSProxyRequiresTrustedCertificate(t *testing.T) {
	proxy := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !r.URL.IsAbs() || r.URL.Host != "prices.invalid" {
			t.Error("missing absolute proxy target")
		}
		fmt.Fprint(w, "secure")
	}))
	defer proxy.Close()
	ctx := WithProxy(t.Context(), netproxy.Config{Mode: netproxy.Manual, Address: proxy.URL})
	const dest = "http://prices.invalid/catalog"
	if _, err := Fetch(ctx, dest, 3*time.Second, false); !errors.Is(err, netproxy.ErrConnection) {
		t.Errorf("unexpected untrusted TLS result: %v", err)
	}
	client, err := newClient(ctx, dest, 3*time.Second, false)
	if err != nil {
		t.Fatal(err)
	}
	defer client.CloseIdleConnections()
	client.Transport.(*routedTransport).TLSClientConfig = proxy.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	resp, err := client.Get(dest)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	buf, err := io.ReadAll(resp.Body)
	if err != nil || string(buf) != "secure" {
		t.Fatalf("response %q, err %v", buf, err)
	}
}

func TestManualProxyTunnelsHTTPSPriceRequest(t *testing.T) {
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil || r.URL.Path != "/catalog" {
			t.Error("expected HTTPS price request")
		}
		fmt.Fprint(w, "catalog")
	}))
	defer origin.Close()
	var tunnels atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		dest := origin.Listener.Addr().String()
		if r.Method != http.MethodConnect || r.Host != dest {
			t.Error("wrong tunnel destination")
			http.Error(w, "wrong target", http.StatusForbidden)
			return
		}
		upstream, err := net.DialTimeout("tcp", dest, 2*time.Second)
		if err != nil {
			t.Error(err)
			return
		}
		defer upstream.Close()
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		tunnels.Add(1)
		if _, err = io.WriteString(conn, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
			t.Error(err)
			return
		}
		go func() { io.Copy(upstream, conn); upstream.Close() }()
		io.Copy(conn, upstream)
	}))
	defer proxy.Close()
	ctx := WithProxy(t.Context(), netproxy.Config{Mode: netproxy.Manual, Address: proxy.URL})
	url := origin.URL + "/catalog"
	client, err := newClient(ctx, url, 3*time.Second, false)
	if err != nil {
		t.Fatal(err)
	}
	defer client.CloseIdleConnections()
	client.Transport.(*routedTransport).TLSClientConfig = origin.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	resp, err := client.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil || string(body) != "catalog" || tunnels.Load() != 1 {
		t.Fatalf("tunnels %d, response %q, error %v", tunnels.Load(), body, err)
	}
}

func TestProxyReadCancellationReturnsOnlyContextError(t *testing.T) {
	for _, cause := range []error{context.Canceled, context.DeadlineExceeded} {
		err := &net.OpError{Op: "read", Net: "tcp", Addr: &net.TCPAddr{IP: net.IPv4(192, 0, 2, 23), Port: 7897}, Err: cause}
		b := proxyBody{io.NopCloser(iotest.ErrReader(err))}
		if _, got := b.Read(make([]byte, 1)); got != cause {
			t.Errorf("got %v, want %v", got, cause)
		}
	}
}
