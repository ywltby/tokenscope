package ccsimport

import (
	"fmt"
	"math"
	"strings"

	"github.com/ywltby/tokenscope/internal/core/decimal"
	"github.com/ywltby/tokenscope/internal/core/history"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/modelid"
	"github.com/ywltby/tokenscope/internal/core/timeutil"
)

const (
	inputTokenSemanticsLegacy int64 = iota
	inputTokenSemanticsTotal
	inputTokenSemanticsFresh
)

const (
	sessionRequestIDPrefix    = "session:"
	sessionProxyWindowSeconds = 600
)

func mapApp(appType string) (model.AgentKind, bool) {
	if appType == "claude" {
		return model.ClaudeCode, true
	}
	return "", false
}

func rawAppLabel(app model.AgentKind) (string, error) {
	switch app {
	case model.ClaudeCode:
		return "claude", nil
	case model.Codex:
		return "codex", nil
	default:
		return "", fmt.Errorf("CCS 导入不支持应用 %s", app)
	}
}

func freshInput(appType string, semantics int64, input, cacheRead, cacheWrite uint64) uint64 {
	if semantics == inputTokenSemanticsFresh {
		return input
	}
	switch appType {
	case "codex", "gemini", "grokbuild":
	default:
		// Claude's input already excludes caches regardless of the marker.
		return input
	}
	if semantics == inputTokenSemanticsTotal {
		if sum, err := model.CheckedAddU64(cacheRead, cacheWrite); err == nil && input >= sum {
			return input - sum
		}
	} else if input >= cacheRead {
		return input - cacheRead
	}
	// The source SQL leaves the original count when subtraction would
	// underflow. Preserve that accounting, rather than clamping to zero.
	return input
}

func nonNegative(value int64, what, id string) (uint64, error) {
	if value < 0 {
		return 0, fmt.Errorf("%s 为负（%s）", what, id)
	}
	return uint64(value), nil
}

func parseSourceCost(raw *string) *decimal.Decimal {
	if raw == nil {
		return nil
	}
	value, err := decimal.ParseLegacyInput(strings.TrimSpace(*raw))
	if err != nil {
		return nil
	}
	return &value
}

func requestWrite(app model.AgentKind, raw *rawRequest, logicalSource string) (history.EventWrite, error) {
	if raw.RequestID == nil || *raw.RequestID == "" {
		return history.EventWrite{}, fmt.Errorf("request_id 为空，无法作为来源记录")
	}
	requestID := *raw.RequestID
	if raw.CreatedAt <= 0 {
		return history.EventWrite{}, fmt.Errorf("created_at 非法（%s）", requestID)
	}
	if raw.InputTokenSemantics < inputTokenSemanticsLegacy || raw.InputTokenSemantics > inputTokenSemanticsFresh {
		return history.EventWrite{}, fmt.Errorf("未知的 input_token_semantics=%d（%s）", raw.InputTokenSemantics, requestID)
	}
	if strings.TrimSpace(raw.Model) == "" {
		return history.EventWrite{}, fmt.Errorf("模型名为空（%s）", requestID)
	}
	input, err := nonNegative(raw.InputTokens, "input_tokens", requestID)
	if err != nil {
		return history.EventWrite{}, err
	}
	output, err := nonNegative(raw.OutputTokens, "output_tokens", requestID)
	if err != nil {
		return history.EventWrite{}, err
	}
	cacheRead, err := nonNegative(raw.CacheReadTokens, "cache_read_tokens", requestID)
	if err != nil {
		return history.EventWrite{}, err
	}
	cacheWrite, err := nonNegative(raw.CacheCreationTokens, "cache_creation_tokens", requestID)
	if err != nil {
		return history.EventWrite{}, err
	}
	tokens := model.TokenCounts{
		Input:  freshInput(raw.AppType, raw.InputTokenSemantics, input, cacheRead, cacheWrite),
		Output: output, CacheWrite: cacheWrite, CacheRead: cacheRead,
	}
	if uint64(raw.CreatedAt) > math.MaxUint64/1000 {
		return history.EventWrite{}, fmt.Errorf("created_at 无法解释为时间戳（%s）", requestID)
	}
	ts, err := timeutil.TimestampFromUnixMillis(uint64(raw.CreatedAt) * 1000)
	if err != nil {
		return history.EventWrite{}, fmt.Errorf("created_at 无法解释为时间戳（%s）: %w", requestID, err)
	}
	key := logicalSource + "|" + raw.AppType + "|" + raw.DataSource + "|" + requestID
	var recordID, sessionID *string
	if id, ok := strings.CutPrefix(requestID, sessionRequestIDPrefix); ok {
		recordID = &id
	}
	if raw.SessionID != nil && *raw.SessionID != "" {
		sessionID = cloneRequestString(raw.SessionID)
	}
	var aliases []history.EventAlias
	if sessionID != nil {
		switch {
		case recordID != nil && *recordID != "":
			aliases = append(aliases, history.EventAlias{App: app, Scheme: "claude-message", Value: *sessionID + "|" + *recordID})
		case app == model.Codex:
			aliases = append(aliases, history.EventAlias{App: app, Scheme: "codex-usage", Value: codexUsageAlias(*sessionID, raw.Model, tokens)})
		}
	}
	return history.EventWrite{
		EventKey: key, App: app, TS: ts, ObservedAt: ts,
		ModelRaw: raw.Model, ModelIdentity: modelid.IdentityKey(raw.Model),
		SessionID: sessionID, RecordID: recordID, Tokens: tokens,
		Precedence: history.CcsImport, Aliases: aliases,
		Origins: []history.EventOrigin{{
			Kind: "ccs_request", Key: key, App: app, ParserRevision: history.ParserRevision,
			SourceModelRaw: cloneRequestString(&raw.Model), PricingModel: cloneRequestString(raw.PricingModel),
			SourceCostUSD: parseSourceCost(raw.TotalCostUSD), TSPrecisionSeconds: true,
		}},
	}, nil
}

func cloneRequestString(raw *string) *string {
	if raw == nil {
		return nil
	}
	v := *raw
	return &v
}

func codexUsageAlias(sessionID, rawModel string, tokens model.TokenCounts) string {
	return fmt.Sprintf("%s|%s|%d|%d|%d|%d", sessionID, rawModel, tokens.Input, tokens.Output, tokens.CacheWrite, tokens.CacheRead)
}

func sessionRowAliases(app model.AgentKind, raw *rawRequest) []history.EventAlias {
	if raw.SessionID == nil || *raw.SessionID == "" {
		return nil
	}
	session := *raw.SessionID
	switch app {
	case model.ClaudeCode:
		if raw.RequestID == nil {
			return nil
		}
		id, ok := strings.CutPrefix(*raw.RequestID, sessionRequestIDPrefix)
		if id == "" || !ok {
			return nil
		}
		return []history.EventAlias{{App: app, Scheme: "claude-message", Value: session + "|" + id}}
	case model.Codex:
		// Kept for legacy identity computation only. Codex is currently
		// excluded by mapApp and cannot donate aliases or enter a new import.
		if strings.TrimSpace(raw.Model) == "" || raw.InputTokens < 0 || raw.OutputTokens < 0 ||
			raw.CacheReadTokens < 0 || raw.CacheCreationTokens < 0 {
			return nil
		}
		input, read, write := uint64(raw.InputTokens), uint64(raw.CacheReadTokens), uint64(raw.CacheCreationTokens)
		tokens := model.TokenCounts{
			Input:  freshInput(raw.AppType, raw.InputTokenSemantics, input, read, write),
			Output: uint64(raw.OutputTokens), CacheWrite: write, CacheRead: read,
		}
		return []history.EventAlias{{App: app, Scheme: "codex-usage", Value: codexUsageAlias(session, raw.Model, tokens)}}
	default:
		return nil
	}
}

type proxyFingerprint struct {
	app                 string
	input, output, read int64
}

type proxyIndex struct {
	duplicates []bool
	inherited  map[int][]history.EventAlias
}

func proxyKey(raw *rawRequest) proxyFingerprint {
	return proxyFingerprint{app: raw.AppType, input: raw.InputTokens, output: raw.OutputTokens, read: raw.CacheReadTokens}
}

func buildProxyIndex(rows []rawRequest) proxyIndex {
	proxies := make(map[proxyFingerprint][]int)
	for i := range rows {
		row := &rows[i]
		if row.DataSource == "proxy" && row.StatusCode != nil && *row.StatusCode >= 200 && *row.StatusCode < 300 {
			key := proxyKey(row)
			proxies[key] = append(proxies[key], i)
		}
	}
	index := proxyIndex{duplicates: make([]bool, len(rows))}
	for i := range rows {
		row := &rows[i]
		if !ccsSessionSource(row.DataSource) {
			continue
		}
		for _, p := range proxies[proxyKey(row)] {
			proxy := &rows[p]
			if !cacheCreationCompatible(proxy, row) || timestampDistance(proxy.CreatedAt, row.CreatedAt) > sessionProxyWindowSeconds ||
				!ccsModelsCompatible(proxy.Model, row.Model) {
				continue
			}
			index.duplicates[i] = true
			if app, ok := mapApp(row.AppType); ok {
				if aliases := sessionRowAliases(app, row); len(aliases) != 0 {
					if index.inherited == nil {
						index.inherited = make(map[int][]history.EventAlias)
					}
					index.inherited[p] = append(index.inherited[p], aliases...)
				}
			}
			// Rust chooses the first matching successful proxy, not the
			// nearest timestamp or the row with the most detailed price.
			break
		}
	}
	return index
}

func (index proxyIndex) isDuplicateSessionRow(i int) bool {
	return i >= 0 && i < len(index.duplicates) && index.duplicates[i]
}

func (index proxyIndex) inheritAliases(i int, write *history.EventWrite) {
	inherited := index.inherited[i]
	if len(inherited) == 0 {
		return
	}
	type key struct{ scheme, value string }
	seen := make(map[key]struct{}, len(write.Aliases)+len(inherited))
	for _, a := range write.Aliases {
		seen[key{a.Scheme, a.Value}] = struct{}{}
	}
	for _, a := range inherited {
		k := key{a.Scheme, a.Value}
		if _, ok := seen[k]; ok {
			continue
		}
		seen[k] = struct{}{}
		write.Aliases = append(write.Aliases, history.EventAlias{App: write.App, Scheme: a.Scheme, Value: a.Value})
	}
}

func ccsSessionSource(source string) bool {
	switch source {
	case "session_log", "codex_session", "gemini_session", "opencode_session":
		return true
	default:
		return false
	}
}

func cacheCreationCompatible(proxy, session *rawRequest) bool {
	return proxy.CacheCreationTokens == session.CacheCreationTokens ||
		(session.CacheCreationTokens == 0 && session.DataSource != "proxy") ||
		(proxy.CacheCreationTokens == 0 && proxy.InputTokenSemantics == inputTokenSemanticsLegacy && session.DataSource == "codex_session")
}

func ccsModelsCompatible(proxy, session string) bool {
	return ccsFoldASCII(proxy, session) || ccsFoldASCII(proxy, "unknown") || ccsFoldASCII(session, "unknown")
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
