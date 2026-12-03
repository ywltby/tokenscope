package projectpath

import (
	"encoding/binary"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"

	"golang.org/x/net/idna"
)

// Rust url 2.5.8 uses the WHATWG (nontransitional UTS #46) domain profile.
// The ASCII URL denylist is checked separately from DNS label validation.
var fileHostProfile = idna.New(
	idna.MapForLookup(), idna.Transitional(false), idna.StrictDomainName(false),
	idna.CheckHyphens(false), idna.CheckJoiners(true), idna.BidiRule(), idna.VerifyDNSLength(false),
)

func fileURI(after string) (string, bool) {
	if !strings.HasPrefix(after, "/") || strings.ContainsAny(after, "?#") {
		return "", false
	}
	// Inspect the unparsed path before WHATWG can fold dot components.
	// A literal backslash is a separator here, but percent-encoded
	// backslash is not until the final path has been decoded.
	pathPart := strings.TrimPrefix(after, "//")
	start := strings.IndexAny(pathPart, "/\\")
	if start < 0 {
		return "", false
	}
	for raw := range strings.FieldsFuncSeq(pathPart[start:], func(r rune) bool { return r == '/' || r == '\\' }) {
		component, err := url.PathUnescape(raw)
		if err != nil || !validURIDecoding(component) || component == "." || component == ".." {
			return "", false
		}
	}

	// The v0.11 parser is WHATWG, not Go's general net/url parser. Implement
	// only its file scheme path/authority rules. No URL is ever opened.
	input := strings.TrimRightFunc(after, func(r rune) bool { return r <= ' ' })
	input = strings.Map(func(r rune) rune {
		switch r {
		case '\t', '\r', '\n':
			return -1
		case '\\':
			return '/'
		default:
			return r
		}
	}, input)

	host, path := "", input
	if rest, ok := strings.CutPrefix(input, "//"); ok {
		authority, suffix, slash := strings.Cut(rest, "/")
		path = "/" + suffix
		switch {
		case driveSegment(authority):
			// WHATWG treats file://C:/dir as a local drive URL, not
			// as a named host with an empty port.
			path = "/" + authority
			if slash {
				path += "/" + suffix
			}
		case authority != "":
			var ok bool
			host, ok = fileHost(authority)
			if !ok {
				return "", false
			}
			if host == "localhost" {
				host, path = "", "/"+path
			}
		default:
			// With an empty authority the pinned file URL parser inserts
			// a slash before consuming its path's leading slash. It trims
			// the empty leading segment after drive-letter recognition.
			path = "/" + path
		}
	}
	rawPath, host := canonicalFilePath(path, host)
	decoded, err := url.PathUnescape(rawPath)
	if err != nil || !validURIDecoding(decoded) {
		return "", false
	}
	if host != "" {
		return uncPath("//" + host + decoded)
	}
	local := decoded[1:]
	if len(local) >= 2 && asciiLetter(local[0]) && local[1] == ':' {
		if len(local) == 2 {
			return windowsPath(local + "/")
		}
		return windowsPath(local)
	}
	return posixPath(decoded)
}

func validURIDecoding(s string) bool {
	return strings.IndexByte(s, 0) < 0 && utf8.ValidString(s)
}

func driveSegment(s string) bool {
	return len(s) == 2 && asciiLetter(s[0]) && (s[1] == ':' || s[1] == '|')
}

func canonicalFilePath(path, host string) (string, string) {
	parts := strings.Split(strings.TrimPrefix(path, "/"), "/")
	out := parts[:0]
	for i, part := range parts {
		switch asciiLower(part) {
		case ".", "%2e":
			// The raw guard has already rejected real/encoded dot
			// segments. Match the pinned parser if stripping a TAB
			// or newline creates such a segment in the URL state.
			if i == len(parts)-1 {
				out = append(out, "")
			}
			continue
		case "..", "%2e.", ".%2e", "%2e%2e":
			if len(out) != 0 && !driveSegment(out[len(out)-1]) {
				out = out[:len(out)-1]
			}
			if i == len(parts)-1 {
				out = append(out, "")
			}
			continue
		}
		if len(out) == 0 && driveSegment(part) {
			part, host = part[:1]+":", ""
		}
		out = append(out, part)
	}
	return "/" + strings.TrimLeft(strings.Join(out, "/"), "/"), host
}

func fileHost(raw string) (string, bool) {
	if strings.HasPrefix(raw, "[") {
		if !strings.HasSuffix(raw, "]") {
			return "", false
		}
		addr, err := netip.ParseAddr(raw[1 : len(raw)-1])
		if err != nil || !addr.Is6() || addr.Zone() != "" {
			return "", false
		}
		if addr.Is4In6() {
			// WHATWG serializes IPv4-mapped segments as hex words.
			bytes := addr.As16()
			return "[::ffff:" + strconv.FormatUint(uint64(binary.BigEndian.Uint16(bytes[12:14])), 16) +
				":" + strconv.FormatUint(uint64(binary.BigEndian.Uint16(bytes[14:])), 16) + "]", true
		}
		return "[" + addr.String() + "]", true
	}
	unescaped, err := url.PathUnescape(raw)
	if err != nil || !validURIDecoding(unescaped) {
		return "", false
	}
	host, err := fileHostProfile.ToASCII(unescaped)
	if err != nil || host == "" || strings.IndexFunc(host, func(r rune) bool {
		return r <= ' ' || r == 0x7f || strings.ContainsRune("%#/:<>?@[\\]^|", r)
	}) >= 0 {
		return "", false
	}
	return ipv4OrDomain(host)
}

// fileIPv4Number implements the WHATWG zero/octal/hex notation, preserving
// the distinction between a non-number and a numeral that overflows.
func fileIPv4Number(s string) (uint32, bool, bool) {
	if s == "" {
		return 0, false, false
	}
	base := 10
	if strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X") {
		s, base = s[2:], 16
	} else if len(s) >= 2 && s[0] == '0' {
		s, base = s[1:], 8
	}
	if s == "" {
		return 0, true, true
	}
	for i := range len(s) {
		c := s[i]
		if c >= '0' && c <= '9' && int(c-'0') < base {
			continue
		}
		if base != 16 || c|0x20 < 'a' || c|0x20 > 'f' {
			return 0, false, false
		}
	}
	n, err := strconv.ParseUint(s, base, 32)
	return uint32(n), true, err == nil
}

func decimalDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func ipv4OrDomain(host string) (string, bool) {
	withoutFinalDot := strings.TrimSuffix(host, ".")
	parts := strings.Split(withoutFinalDot, ".")
	last := parts[len(parts)-1]
	_, numeric, _ := fileIPv4Number(last)
	if !decimalDigits(last) && !numeric {
		return host, true
	}
	if len(parts) > 4 {
		return "", false
	}
	var address uint32
	for i, part := range parts {
		n, _, ok := fileIPv4Number(part)
		if !ok {
			return "", false
		}
		if i < len(parts)-1 {
			if n > 255 {
				return "", false
			}
			address |= n << (8 * (3 - i))
		} else {
			if n > ^uint32(0)>>(8*i) {
				return "", false
			}
			address |= n
		}
	}
	return netip.AddrFrom4([4]byte{byte(address >> 24), byte(address >> 16), byte(address >> 8), byte(address)}).String(), true
}
