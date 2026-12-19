//go:build windows

package netproxy

import (
	"context"
	"errors"
	"net/url"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	winHTTP      = windows.NewLazySystemDLL("winhttp.dll")
	readUser     = winHTTP.NewProc("WinHttpGetIEProxyConfigForCurrentUser")
	openSession  = winHTTP.NewProc("WinHttpOpen")
	resolveURL   = winHTTP.NewProc("WinHttpGetProxyForUrl")
	closeSession = winHTTP.NewProc("WinHttpCloseHandle")
	globalFree   = windows.NewLazySystemDLL("kernel32.dll").NewProc("GlobalFree")
	// A synchronous WinHTTP lookup owns its session until the native call
	// returns. Bound outstanding work even if a PAC server stalls past cancel.
	lookups = make(chan struct{}, 2)
)

type userConfig struct {
	autoDetect              uint32
	script, servers, bypass *uint16
}
type autoOptions struct {
	flags, detect            uint32
	script                   *uint16
	reserved                 uintptr
	reservedFlags, autoLogon uint32
}
type proxyInfo struct {
	access          uint32
	servers, bypass *uint16
}

func freeStrings(values ...*uint16) {
	for _, s := range values {
		if s != nil {
			globalFree.Call(uintptr(unsafe.Pointer(s)))
		}
	}
}

func resolveSystem(ctx context.Context, target *url.URL) (*url.URL, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	select {
	case lookups <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	type result struct {
		u   *url.URL
		err error
	}
	done := make(chan result, 1)
	go func() {
		defer func() { <-lookups }()
		u, err := userProxy(target)
		done <- result{u, err}
	}()
	select {
	case r := <-done:
		return r.u, r.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func userProxy(target *url.URL) (*url.URL, error) {
	var cfg userConfig
	ok, _, err := readUser.Call(uintptr(unsafe.Pointer(&cfg)))
	if ok == 0 {
		if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
			return nil, nil
		}
		return nil, ErrSystem
	}
	defer freeStrings(cfg.script, cfg.servers, cfg.bypass)
	if cfg.script != nil || cfg.autoDetect != 0 {
		u, err := automaticProxy(target, cfg)
		if err == nil {
			return u, nil
		}
		// Auto-detect is on by default on many Windows machines with no
		// published WPAD configuration. Only that absence permits direct fallback.
		if cfg.servers == nil && (cfg.script != nil || !errors.Is(err, windows.Errno(12180))) {
			return nil, ErrSystem
		}
	}
	return windowsRoute(target, windows.UTF16PtrToString(cfg.servers), windows.UTF16PtrToString(cfg.bypass))
}

func automaticProxy(target *url.URL, cfg userConfig) (*url.URL, error) {
	const (
		noProxy    = 1
		namedProxy = 3
		autoDetect = 1
		configURL  = 2
		dhcpAndDNS = 3
	)
	session, _, _ := openSession.Call(0, noProxy, 0, 0, 0)
	if session == 0 {
		return nil, ErrSystem
	}
	defer closeSession.Call(session)
	// Do not send Windows credentials to an automatic configuration server.
	opts := autoOptions{flags: autoDetect, detect: dhcpAndDNS}
	if cfg.script != nil {
		opts = autoOptions{flags: configURL, script: cfg.script}
	}
	dest, err := windows.UTF16PtrFromString(target.String())
	if err != nil {
		return nil, ErrSystem
	}
	var info proxyInfo
	ok, _, callErr := resolveURL.Call(session, uintptr(unsafe.Pointer(dest)), uintptr(unsafe.Pointer(&opts)), uintptr(unsafe.Pointer(&info)))
	if ok == 0 {
		return nil, callErr
	}
	defer freeStrings(info.servers, info.bypass)
	if info.access == noProxy {
		return nil, nil
	}
	if info.access != namedProxy || info.servers == nil {
		return nil, ErrSystem
	}
	return windowsRoute(target, windows.UTF16PtrToString(info.servers), windows.UTF16PtrToString(info.bypass))
}
