//go:build windows

package netproxy

import (
	"context"
	"errors"
	"net"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	winHTTP        = windows.NewLazySystemDLL("winhttp.dll")
	readUser       = winHTTP.NewProc("WinHttpGetIEProxyConfigForCurrentUser")
	openSession    = winHTTP.NewProc("WinHttpOpen")
	createResolver = winHTTP.NewProc("WinHttpCreateProxyResolver")
	setCallback    = winHTTP.NewProc("WinHttpSetStatusCallback")
	resolveURL     = winHTTP.NewProc("WinHttpGetProxyForUrlEx")
	getResult      = winHTTP.NewProc("WinHttpGetProxyResult")
	freeResult     = winHTTP.NewProc("WinHttpFreeProxyResult")
	closeSession   = winHTTP.NewProc("WinHttpCloseHandle")
	globalFree     = windows.NewLazySystemDLL("kernel32.dll").NewProc("GlobalFree")
	callback       = windows.NewCallback(proxyStatus)
	nextLookup     atomic.Uintptr
	lookups        sync.Map // numeric callback context -> buffered completion channel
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
type proxyResult struct {
	count   uint32
	entries *proxyEntry
}
type proxyEntry struct {
	proxy, bypass, scheme uint32
	host                  *uint16
	port                  uint16
}
type asyncResult struct {
	result uintptr
	code   uint32
}

const (
	requestError  = 0x00200000
	proxyComplete = 0x01000000
)

// Never retain Go pointers in WinHTTP. A late notification after cancellation
// cannot complete a different request even if the handle has been reused.
func proxyStatus(_ uintptr, id uintptr, status uint32, info *asyncResult, size uint32) uintptr {
	if status != requestError && status != proxyComplete {
		return 0
	}
	if ch, ok := lookups.LoadAndDelete(id); ok {
		var err error
		if status == requestError {
			err = ErrSystem
			if info != nil && size >= uint32(unsafe.Sizeof(*info)) && info.code != 0 {
				err = windows.Errno(info.code)
			}
		}
		ch.(chan error) <- err
	}
	return 0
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
		u, err := automaticProxy(ctx, target, cfg)
		if err == nil {
			return u, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// Auto-detect is on by default on many Windows machines with no
		// published WPAD configuration. Only that absence permits direct fallback.
		if errors.Is(err, ErrSystem) || cfg.servers == nil && (cfg.script != nil || !errors.Is(err, windows.Errno(12180))) {
			return nil, ErrSystem
		}
	}
	return windowsRoute(target, windows.UTF16PtrToString(cfg.servers), windows.UTF16PtrToString(cfg.bypass))
}

func automaticProxy(ctx context.Context, target *url.URL, cfg userConfig) (*url.URL, error) {
	if cfg.script != nil {
		script, closeScript, err := preparePAC(ctx, windows.UTF16PtrToString(cfg.script))
		if err != nil {
			return nil, err
		}
		defer closeScript()
		cfg.script = script
	}
	const (
		noProxy    = 1
		async      = 0x10000000
		autoDetect = 1
		configURL  = 2
		dhcpAndDNS = 3
	)
	session, _, _ := openSession.Call(0, noProxy, 0, 0, async)
	if session == 0 {
		return nil, ErrSystem
	}
	defer closeSession.Call(session)
	if prev, _, _ := setCallback.Call(session, callback, requestError|proxyComplete, 0); prev == ^uintptr(0) {
		return nil, ErrSystem
	}
	var resolver uintptr
	if code, _, _ := createResolver.Call(session, uintptr(unsafe.Pointer(&resolver))); code != 0 {
		return nil, ErrSystem
	}
	defer closeSession.Call(resolver)
	// Do not send Windows credentials to an automatic configuration server.
	opts := autoOptions{flags: autoDetect, detect: dhcpAndDNS}
	if cfg.script != nil {
		opts = autoOptions{flags: configURL, script: cfg.script}
	}
	dest, err := windows.UTF16PtrFromString(target.String())
	if err != nil {
		return nil, ErrSystem
	}
	id := nextLookup.Add(1)
	done := make(chan error, 1)
	lookups.Store(id, done)
	defer lookups.Delete(id)
	code, _, _ := resolveURL.Call(resolver, uintptr(unsafe.Pointer(dest)), uintptr(unsafe.Pointer(&opts)), id)
	if windows.Errno(code) != windows.ERROR_IO_PENDING {
		return nil, windows.Errno(code)
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case err := <-done:
		if err != nil {
			return nil, err
		}
	}
	var result proxyResult
	if code, _, _ := getResult.Call(resolver, uintptr(unsafe.Pointer(&result))); code != 0 {
		return nil, ErrSystem
	}
	defer freeResult.Call(uintptr(unsafe.Pointer(&result)))
	if result.count == 0 || result.entries == nil {
		return nil, ErrSystem
	}
	// Preserve the first PAC choice. Do not retry a failed proxy over DIRECT.
	entry := result.entries
	if entry.proxy == 0 {
		return nil, nil
	}
	host := windows.UTF16PtrToString(entry.host)
	if host == "" || entry.port == 0 {
		return nil, ErrSystem
	}
	var scheme string
	switch entry.scheme {
	case 1:
		scheme = "http"
	case 2:
		scheme = "https"
	case 4:
		// Some WinHTTP versions recognize the SOCKS prefix of a SOCKS5
		// directive but leave the version token in front of the hostname.
		if len(host) > 1 && host[0] == '5' && (host[1] == ' ' || host[1] == '\t') {
			host = strings.TrimLeft(host[1:], " \t")
		}
		scheme = "socks5"
	default:
		return nil, ErrSystem
	}
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = host[1 : len(host)-1]
	}
	return systemEndpoint(scheme + "://" + net.JoinHostPort(host, strconv.Itoa(int(entry.port))))
}
