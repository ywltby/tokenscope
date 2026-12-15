package history

// CCSSessionSource lists sources eligible for the CCS proxy duplicate filter.
func CCSSessionSource(source string) bool {
	switch source {
	case "session_log", "codex_session", "gemini_session", "opencode_session":
		return true
	default:
		return false
	}
}

// CCSProxyCompatible keeps native replay and CCS import on the same
// second-resolution time window and raw model matching rules.
func CCSProxyCompatible(proxyTime, sessionTime int64, proxy, session string) bool {
	return timestampDistance(proxyTime, sessionTime) <= 600 &&
		(ccsFoldASCII(proxy, session) || ccsFoldASCII(proxy, "unknown") || ccsFoldASCII(session, "unknown"))
}

func ccsFoldASCII(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range len(a) {
		x, y := a[i], b[i]
		if x >= 'A' && x <= 'Z' {
			x += 'a' - 'A'
		}
		if y >= 'A' && y <= 'Z' {
			y += 'a' - 'A'
		}
		if x != y {
			return false
		}
	}
	return true
}

// timestampDistance can represent all differences between signed i64 inputs.
// For a >= b, a−b is in [0,2^64−1], so its unsigned modular representation is
// exact even when the inputs cross zero. No signed subtraction or abs(MinInt64).
func timestampDistance(a, b int64) uint64 {
	if a < b {
		a, b = b, a
	}
	return uint64(a) - uint64(b)
}
