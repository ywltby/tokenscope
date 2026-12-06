// Package pricinghttp fetches explicit online pricing snapshots.
package pricinghttp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

const maxBody = 10 << 20
const maxRedirects = 10

var (
	ErrAcceptanceOrigin = errors.New("acceptance pricing request leaves its configured loopback origin")
	ErrTooManyRedirects = errors.New("too many pricing HTTP redirects")
	ErrBodyTooLarge     = errors.New("decoded pricing response exceeds 10 MiB")
)

// Fetch reads the decoded response with the locked source-specific timeout.
// Only the acceptance path restricts the origin and disables environment proxy use.
func Fetch(ctx context.Context, endpoint string, timeout time.Duration, acceptanceOnly bool) ([]byte, error) {
	client, err := newClient(endpoint, timeout, acceptanceOnly)
	if err != nil {
		return nil, err
	}
	if acceptanceOnly {
		defer client.CloseIdleConnections()
	}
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

func newClient(endpoint string, timeout time.Duration, acceptanceOnly bool) (*http.Client, error) {
	client := &http.Client{Timeout: timeout}
	var origin string
	if acceptanceOnly {
		parsed, err := url.Parse(endpoint)
		if err != nil || !loopbackOrigin(parsed) {
			return nil, ErrAcceptanceOrigin
		}
		origin = parsed.Host
		transport := &http.Transport{}
		if defaults, ok := http.DefaultTransport.(*http.Transport); ok {
			transport = defaults.Clone()
		}
		transport.Proxy = nil
		client.Transport = transport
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

func loopbackOrigin(u *url.URL) bool {
	if u == nil || u.Scheme != "http" || u.Hostname() != "127.0.0.1" || u.User != nil || u.Opaque != "" {
		return false
	}
	port, err := strconv.ParseUint(u.Port(), 10, 16)
	return err == nil && port != 0
}
