// Package netproxy selects a per-request route for online price updates.
// It never changes process-wide proxy or HTTP transport settings.
package netproxy

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"

	"golang.org/x/net/http/httpproxy"
	"golang.org/x/net/idna"
)

const (
	System = "system"
	Direct = "direct"
	Manual = "manual"
)

type Config struct {
	Mode    string
	Address string
}

var (
	ErrInvalid     = errors.New("代理配置无效，请检查设置中的代理模式和地址")
	ErrSystem      = errors.New("无法解析 Windows 系统代理，请检查代理或自动配置脚本")
	ErrEnvironment = errors.New("代理环境变量无效，请检查 HTTP_PROXY 或 HTTPS_PROXY")
	ErrConnection  = errors.New("代理连接失败，请检查代理设置及代理服务")
)

func (c Config) Normalized() (Config, error) {
	switch c.Mode {
	case "", System:
		return Config{Mode: System}, nil
	case Direct:
		return Config{Mode: Direct}, nil
	case Manual:
		c.Address = strings.TrimSpace(c.Address)
		if _, err := parseAddress(c.Address, true); err != nil {
			return Config{}, ErrInvalid
		}
		return c, nil
	default:
		return Config{}, ErrInvalid
	}
}

var hostProfile = idna.New(idna.MapForLookup(), idna.BidiRule(), idna.VerifyDNSLength(true))

func validManualHost(host string) bool {
	if net.ParseIP(host) != nil {
		return true
	}
	name, err := hostProfile.ToASCII(host)
	if err != nil || name == "" || name == "." {
		return false
	}
	// A mistyped IPv4 literal should not be treated as a DNS name.
	return strings.Count(name, ".") != 3 || strings.Trim(name, "0123456789.") != ""
}

// Manual entries are endpoints, never credentials or arbitrary paths.
func parseAddress(raw string, manual bool) (*url.URL, error) {
	if !manual && !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.Opaque != "" || strings.ContainsAny(raw, "?#\\") ||
		(u.Path != "" && u.Path != "/") || u.RawPath != "" || strings.HasSuffix(u.Host, ":") ||
		strings.ContainsAny(u.Hostname(), " \t\r\n/@") {
		return nil, ErrInvalid
	}
	switch u.Scheme {
	case "http", "https", "socks5", "socks5h":
	default:
		return nil, ErrInvalid
	}
	if manual && (u.User != nil || u.Port() == "" || u.Scheme == "socks5h" || !validManualHost(u.Hostname())) {
		return nil, ErrInvalid
	}
	if port := u.Port(); port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil || n == 0 {
			return nil, ErrInvalid
		}
	}
	if strings.Contains(u.Hostname(), ":") && (!strings.HasPrefix(u.Host, "[") || net.ParseIP(u.Hostname()) == nil) {
		return nil, ErrInvalid
	}
	u.Path = ""
	return u, nil
}

// EnvironmentNames is deliberately limited to variable names. Values can
// contain credentials or private network information.
func EnvironmentNames() []string {
	env := httpproxy.FromEnvironment()
	var names []string
	if env.HTTPSProxy != "" {
		names = append(names, "HTTPS_PROXY")
	}
	if env.HTTPProxy != "" {
		names = append(names, "HTTP_PROXY")
	}
	if env.NoProxy != "" {
		names = append(names, "NO_PROXY")
	}
	return names
}

type systemResolver func(context.Context, *url.URL) (*url.URL, error)
type Route func(*http.Request) (*url.URL, error)

func New(c Config) (Route, error) {
	return route(c, httpproxy.FromEnvironment(), resolveSystem)
}

func route(c Config, env *httpproxy.Config, system systemResolver) (Route, error) {
	c, err := c.Normalized()
	if err != nil {
		return nil, err
	}
	switch c.Mode {
	case Direct:
		return nil, nil
	case Manual:
		u, _ := parseAddress(c.Address, true)
		return http.ProxyURL(u), nil
	}
	// A dummy endpoint lets the Go matcher evaluate NO_PROXY, including CIDRs
	// and port-specific rules, even when Windows supplies the actual proxy.
	const dummy = "http://proxy.invalid"
	match := (&httpproxy.Config{HTTPProxy: dummy, HTTPSProxy: dummy, NoProxy: env.NoProxy}).ProxyFunc()
	return func(req *http.Request) (*url.URL, error) {
		u := req.URL
		if proxy, _ := match(u); proxy == nil {
			return nil, nil
		}
		raw := env.HTTPSProxy
		if u.Scheme == "http" {
			raw = env.HTTPProxy
			if env.CGI && raw != "" {
				return nil, ErrEnvironment
			}
		}
		if raw != "" {
			endpoint, err := parseAddress(raw, false)
			if err != nil {
				return nil, ErrEnvironment
			}
			return endpoint, nil
		}
		return system(req.Context(), u)
	}, nil
}

// Windows uses semicolon-separated per-protocol assignments or one
// endpoint for all protocols. An https= entry describes the destination
// protocol, and commonly still uses an HTTP CONNECT proxy.
func windowsRoute(target *url.URL, servers, bypass string) (*url.URL, error) {
	host := strings.ToLower(target.Hostname())
	port := target.Port()
	if port == "" {
		if target.Scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}
	split := func(r rune) bool { return r == ';' || r == ' ' || r == '\t' || r == '\n' || r == '\r' }
	for _, pattern := range strings.FieldsFunc(strings.ToLower(bypass), split) {
		if pattern == "<local>" && !strings.ContainsAny(host, ".:") {
			return nil, nil
		}
		for _, value := range []string{host, net.JoinHostPort(host, port)} {
			if pattern == value {
				return nil, nil
			}
			if ok, _ := path.Match(pattern, value); ok {
				return nil, nil
			}
		}
	}
	var fallback, socks string
	var hasSOCKS bool
	for _, entry := range strings.FieldsFunc(servers, split) {
		scheme, endpoint, assigned := strings.Cut(entry, "=")
		if assigned {
			if strings.EqualFold(scheme, "socks") || strings.EqualFold(scheme, "socks5") {
				socks, hasSOCKS = endpoint, true
			}
			if strings.EqualFold(scheme, target.Scheme) {
				fallback = endpoint
				if fallback == "" {
					return nil, ErrSystem
				}
				break
			}
		} else if fallback == "" {
			fallback = entry
		}
	}
	if fallback == "" && hasSOCKS {
		if !strings.Contains(socks, "://") {
			socks = "socks5://" + socks
		}
		u, err := systemEndpoint(socks)
		if err != nil || (u.Scheme != "socks5" && u.Scheme != "socks5h") {
			return nil, ErrSystem
		}
		return u, nil
	}
	if fallback == "" || strings.EqualFold(fallback, "DIRECT") {
		return nil, nil
	}
	return systemEndpoint(fallback)
}

func systemEndpoint(raw string) (*url.URL, error) {
	u, err := parseAddress(raw, false)
	if err != nil || u.User != nil {
		return nil, ErrSystem
	}
	return u, nil
}
