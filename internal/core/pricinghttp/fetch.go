// Package pricinghttp fetches explicit online pricing snapshots.
package pricinghttp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/ywltby/tokenscope/internal/core/netproxy"
)

const maxBody = 10 << 20
const maxRedirects = 10

var (
	ErrAcceptanceOrigin = errors.New("acceptance pricing request leaves its configured loopback origin")
	ErrTooManyRedirects = errors.New("too many pricing HTTP redirects")
	ErrBodyTooLarge     = errors.New("decoded pricing response exceeds 10 MiB")
)

type proxyKey struct{}

// WithProxy freezes the settings chosen for both requests of a single sync.
func WithProxy(ctx context.Context, c netproxy.Config) context.Context {
	return context.WithValue(ctx, proxyKey{}, c)
}

// Fetch reads the decoded response with the locked source-specific timeout.
// Only the acceptance path restricts the origin and disables environment proxy use.
func Fetch(ctx context.Context, endpoint string, timeout time.Duration, acceptanceOnly bool) ([]byte, error) {
	client, err := newClient(ctx, endpoint, timeout, acceptanceOnly)
	if err != nil {
		return nil, err
	}
	defer client.CloseIdleConnections()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("User-Agent", "tokenscope")
	response, err := client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode >= 400 {
		return nil, fmt.Errorf("pricing HTTP status %d", response.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, maxBody+1))
	if err != nil {
		return nil, err
	}
	if len(body) > maxBody {
		return nil, ErrBodyTooLarge
	}
	return body, nil
}

func newClient(ctx context.Context, endpoint string, timeout time.Duration, acceptanceOnly bool) (*http.Client, error) {
	client := &http.Client{Timeout: timeout}
	var origin string
	transport := &http.Transport{}
	if defaults, ok := http.DefaultTransport.(*http.Transport); ok {
		transport = defaults.Clone()
	}
	transport.Proxy = nil
	client.Transport = transport
	if acceptanceOnly {
		parsed, err := url.Parse(endpoint)
		if err != nil || !loopbackOrigin(parsed) {
			return nil, ErrAcceptanceOrigin
		}
		origin = parsed.Host
	} else {
		cfg, _ := ctx.Value(proxyKey{}).(netproxy.Config)
		route, err := netproxy.New(cfg)
		if err != nil {
			return nil, err
		}
		if route != nil {
			transport.Proxy = func(r *http.Request) (*url.URL, error) {
				u, _ := r.Context().Value(endpointKey{}).(*url.URL)
				return u, nil
			}
			client.Transport = &routedTransport{transport, route}
		}
	}
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if acceptanceOnly && (!loopbackOrigin(req.URL) || req.URL.Host != origin) {
			return ErrAcceptanceOrigin
		}
		if len(via) > maxRedirects {
			return ErrTooManyRedirects
		}
		return nil
	}
	return client, nil
}

// Avoid exposing the address or credentials from a failed proxy dial in
// sync notifications and logs. Preserve cancellation and direct TLS errors.
type endpointKey struct{}
type routedTransport struct {
	*http.Transport
	route netproxy.Route
}

func (t *routedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	endpoint, err := t.route(req)
	if err != nil {
		if req.Body != nil {
			req.Body.Close()
		}
		return nil, err
	}
	if endpoint == nil {
		return t.Transport.RoundTrip(req)
	}
	response, err := t.Transport.RoundTrip(req.WithContext(context.WithValue(req.Context(), endpointKey{}, endpoint)))
	if err == nil {
		response.Body = proxyBody{response.Body}
		return response, nil
	}
	if req.Context().Err() != nil {
		return nil, req.Context().Err()
	}
	return nil, netproxy.ErrConnection
}

// A proxy may disconnect after sending headers. TCP errors can include
// its address even when the initial RoundTrip completed successfully.
type proxyBody struct{ io.ReadCloser }

func (b proxyBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	var op *net.OpError
	if err != nil && errors.As(err, &op) {
		switch {
		case errors.Is(err, context.Canceled):
			return n, context.Canceled
		case errors.Is(err, context.DeadlineExceeded):
			return n, context.DeadlineExceeded
		}
		return n, netproxy.ErrConnection
	}
	return n, err
}

func loopbackOrigin(u *url.URL) bool {
	if u == nil || u.Scheme != "http" || u.Hostname() != "127.0.0.1" || u.User != nil || u.Opaque != "" {
		return false
	}
	port, err := strconv.ParseUint(u.Port(), 10, 16)
	return err == nil && port != 0
}
