//go:build windows

package netproxy

import (
	"bytes"
	"context"
	"crypto/rand"
	"io"
	"log"
	"net"
	"net/http"
	"strconv"
	"time"

	"golang.org/x/sys/windows"
)

// Some WinHTTP versions discard an unrecognized SOCKS5 entry before returning
// results, even selecting a subsequent DIRECT. Normalize the computed choice
// inside the Windows PAC engine. Never rewrite literals in the user's script.
const pacAdapter = `
;(function (wrap) {
    if (typeof FindProxyForURL == "function") FindProxyForURL = wrap(FindProxyForURL);
    if (typeof FindProxyForURLEx == "function") FindProxyForURLEx = wrap(FindProxyForURLEx);
})(function (find) {
    return function (url, host) {
        var choice = find(url, host);
        if (typeof choice != "string") return choice;
        return choice.replace(/(^|;)\s*SOCKS5\s+/ig, "$1SOCKS ");
    };
});
`

// WinHTTP takes a URL, not script bytes. Serve the adapted script only on
// loopback at an unguessable path for the lifetime of this one resolution.
// Leave discovery (WPAD) entirely to Windows.
func preparePAC(ctx context.Context, source string) (*uint16, func(), error) {
	data, err := downloadPAC(ctx, source)
	if err != nil {
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		return nil, nil, ErrSystem
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, nil, ErrSystem
	}
	host := listener.Addr().String()
	path := "/" + rand.Text() + ".pac"
	script, err := windows.UTF16PtrFromString("http://" + host + path)
	if err != nil {
		listener.Close()
		return nil, nil, ErrSystem
	}
	server := &http.Server{
		ReadTimeout:  5 * time.Second,
		WriteTimeout: 5 * time.Second,
		ErrorLog:     log.New(io.Discard, "", 0),
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet || r.Host != host || r.RequestURI != path {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/x-ns-proxy-autoconfig")
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Content-Length", strconv.Itoa(len(data)))
			w.Write(data)
		}),
	}
	go server.Serve(listener)
	return script, func() { server.Close() }, nil
}

func downloadPAC(ctx context.Context, source string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, source, nil)
	if err != nil || req.URL.Hostname() == "" || req.URL.User != nil ||
		(req.URL.Scheme != "http" && req.URL.Scheme != "https") {
		return nil, ErrSystem
	}
	// Bootstrap directly, without proxy recursion, cookies or credentials.
	client := &http.Client{
		Transport: &http.Transport{DisableKeepAlives: true},
		Timeout:   10 * time.Second,
		CheckRedirect: func(next *http.Request, via []*http.Request) error {
			if len(via) >= 5 || next.URL.User != nil ||
				(via[len(via)-1].URL.Scheme == "https" && next.URL.Scheme != "https") {
				return ErrSystem
			}
			next.Header.Del("Referer")
			return nil
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, ErrSystem
	}
	defer resp.Body.Close()
	const limit = 1<<20 - int64(len(pacAdapter))
	if resp.StatusCode != http.StatusOK || resp.ContentLength > limit {
		return nil, ErrSystem
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	// A NUL could truncate the script before the adapter runs.
	if err != nil || len(data) == 0 || int64(len(data)) > limit || bytes.IndexByte(data, 0) >= 0 {
		return nil, ErrSystem
	}
	return append(data, pacAdapter...), nil
}
