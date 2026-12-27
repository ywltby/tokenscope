package ccsimport

import (
	"context"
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

const sessionRequestIDPrefix = "session:"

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
	key := requestKey(logicalSource, raw)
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
			aliases = append(aliases, history.EventAlias{App: app, Scheme: "claude-message", Value: model.IdentityPair(*sessionID, *recordID)})
		case app == model.Codex:
			aliases = append(aliases, history.EventAlias{App: app, Scheme: "codex-usage", Value: model.CodexUsageAlias(*sessionID, raw.Model, tokens)})
		}
	}
	return history.EventWrite{
		EventKey: key, App: app, TS: ts, ObservedAt: ts,
		// pricing_tier describes Codex surcharges or peak pricing. It
		// cannot attest to the speed of a Claude request.
		RequestSettings: model.RequestSettings{ReasoningEffort: model.EffortIdentifier(raw.ReasoningEffort)},
		ModelRaw:        raw.Model, ModelIdentity: modelid.IdentityKey(raw.Model),
		SessionID: sessionID, RecordID: recordID, Tokens: tokens,
		Precedence: history.CcsImport, Aliases: aliases,
		Origins: []history.EventOrigin{{
			Kind: "ccs_request", Key: key, App: app, ParserRevision: history.ParserRevision,
			SourceModelRaw: cloneRequestString(&raw.Model), PricingModel: cloneRequestString(raw.PricingModel),
			SourceCostUSD: parseSourceCost(raw.TotalCostUSD), TSPrecisionSeconds: true,
			CCSSuccessfulProxy: successfulProxy(raw),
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
		return []history.EventAlias{{App: app, Scheme: "claude-message", Value: model.IdentityPair(session, id)}}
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
		return []history.EventAlias{{App: app, Scheme: "codex-usage", Value: model.CodexUsageAlias(session, raw.Model, tokens)}}
	default:
		return nil
	}
}

type proxyFingerprint struct {
	app                 string
	input, output, read int64
}

type proxyIndex struct {
	duplicates   []bool
	inherited    map[int][]history.EventAlias
	session      map[int]proxySession
	splits       map[int]*history.ClaudeProxySplit
	legacyGroups map[int]bool // old multi-message owners still requiring proof
}

type proxySession struct {
	write    int // index of the validated donor before compaction
	legacy   bool
	previous *history.ClaudeProxyClaims
}

func proxyKey(raw *rawRequest) proxyFingerprint {
	return proxyFingerprint{app: raw.AppType, input: raw.InputTokens, output: raw.OutputTokens, read: raw.CacheReadTokens}
}

func proxyDonationConflict(proxy, donor *rawRequest) bool {
	if donor.AppType != "claude" || donor.SessionID == nil || *donor.SessionID == "" || donor.RequestID == nil {
		return false
	}
	if message, ok := strings.CutPrefix(*donor.RequestID, sessionRequestIDPrefix); !ok || message == "" {
		return false
	}
	if proxy.SessionID != nil && *proxy.SessionID != "" && *proxy.SessionID != *donor.SessionID {
		return true
	}
	if proxy.RequestID == nil {
		return false
	}
	message, ok := strings.CutPrefix(*proxy.RequestID, sessionRequestIDPrefix)
	return ok && message != "" && *proxy.RequestID != *donor.RequestID
}

func requestKey(source string, row *rawRequest) string {
	return source + "|" + row.AppType + "|" + row.DataSource + "|" + *row.RequestID
}

type proxyDonation struct {
	donor, proxy int
	alias        history.EventAlias
	fixed        bool
	write        int
	previous     *history.ClaudeProxyClaims
}

type proxyMatcher struct {
	snap     *history.ReadSnapshot
	rows     []rawRequest
	proxies  map[proxyFingerprint][]int
	declared map[history.EventAlias]int
	bindings map[int]history.ClaudeProxyBinding
}

func proxyUsageMatches(proxy, donor *rawRequest) bool {
	return cacheCreationCompatible(proxy, donor) && history.CCSProxyCompatible(proxy.CreatedAt, donor.CreatedAt, proxy.Model, donor.Model)
}

func (m proxyMatcher) compatible(ctx context.Context, p int, donor *rawRequest) (bool, error) {
	proxy := &m.rows[p]
	if proxyDonationConflict(proxy, donor) {
		return false, nil
	}
	if m.snap == nil || len(m.proxies[proxyKey(donor)]) == 1 {
		return true, nil
	}
	b, err := m.binding(ctx, p)
	return !b.Conflicts(*donor.SessionID, strings.TrimPrefix(*donor.RequestID, sessionRequestIDPrefix)), err
}

func (m proxyMatcher) binding(ctx context.Context, p int) (history.ClaudeProxyBinding, error) {
	b, ok := m.bindings[p]
	if !ok {
		var err error
		b, err = m.snap.ClaudeProxyBinding(ctx, requestKey(LogicalSource, &m.rows[p]))
		if err != nil {
			return b, err
		}
		m.bindings[p] = b
	}
	return b, nil
}

// An existing owner wins even when it occurs last. If it has left
// the snapshot, the session is still accounted for, but no new proxy
// should receive the alias. Keep all-conflict batches on the normal
// validation path so preview and commit both reject them.
func (m proxyMatcher) selectProxy(ctx context.Context, row *rawRequest, aliases []history.EventAlias, owner string) (selected int, duplicate, fixed bool, err error) {
	if m.snap != nil && owner == "" && len(aliases) > 0 {
		owner, err = m.snap.ClaudeMessageProxy(ctx, aliases[0].Value)
		if err != nil {
			return -1, false, false, err
		}
	}
	// A successful proxy can already supply this exact message alias.
	// Donating it to a peer would collapse two distinct proxy requests.
	if len(aliases) == 1 {
		if p, ok := m.declared[aliases[0]]; ok {
			proxy := &m.rows[p]
			if proxyKey(proxy) != proxyKey(row) || !proxyUsageMatches(proxy, row) {
				return -1, false, false, nil
			}
			return p, true, true, nil
		}
	}
	fallback, occupied := -1, -1
	for _, p := range m.proxies[proxyKey(row)] {
		proxy := &m.rows[p]
		if !proxyUsageMatches(proxy, row) {
			continue
		}
		if len(aliases) == 0 {
			return -1, true, false, nil
		}
		if fallback == -1 {
			fallback = p
		}
		if owner != "" {
			if proxyDonationConflict(proxy, row) {
				continue
			}
			if requestKey(LogicalSource, proxy) == owner {
				return p, true, true, nil
			}
			duplicate = true
			continue
		}
		ok, err := m.compatible(ctx, p, row)
		if err != nil {
			return -1, false, false, err
		}
		if ok {
			return p, true, false, nil
		}
		if occupied < 0 && !proxyDonationConflict(proxy, row) {
			occupied = p
		}
	}
	if duplicate {
		return -1, true, true, nil
	}
	if occupied >= 0 {
		// Only the promoted row conflicts, not the original CCS proxy.
		// The incoming donor is new. It does not prove an old claim.
		return occupied, true, false, nil
	}
	return fallback, fallback != -1, true, nil
}

// Retain first choices where possible. An unassigned message can displace
// a whole chain of earlier choices, but never a confirmed historical owner.
// Generate edges on demand: a dense fingerprint group must not require a
// matrix of donor/proxy pairs or recursion proportional to the import size.
func (m proxyMatcher) distribute(ctx context.Context, donations []proxyDonation) error {
	owners := make(map[int]int)
	for _, d := range donations {
		if d.fixed {
			owners[d.proxy] = -1
		}
	}
	var unmatched []int
	for i, d := range donations {
		if d.fixed {
			continue
		}
		if _, used := owners[d.proxy]; !used && !m.bindings[d.proxy].Claimed {
			owners[d.proxy] = i
		} else {
			unmatched = append(unmatched, i)
		}
	}
	// Occupied proxies stay occupied, even along an augmenting path.
	// Skip that prefix on subsequent direct assignments and stop once
	// the group is full. Identical fingerprints are common on retries.
	firstFree := make(map[proxyFingerprint]int)
	for _, start := range unmatched {
		if err := ctx.Err(); err != nil {
			return err
		}
		d := &donations[start]
		row := &m.rows[d.donor]
		key := proxyKey(row)
		candidates := m.proxies[key]
		pos := firstFree[key]
		for pos < len(candidates) {
			p := candidates[pos]
			if _, used := owners[p]; !used && !m.bindings[p].Claimed {
				break
			}
			pos++
		}
		firstFree[key] = pos
		if pos == len(candidates) {
			continue
		}
		p := candidates[pos]
		if ok, err := m.canAssign(ctx, p, row); err != nil {
			return err
		} else if ok {
			d.proxy, owners[p] = p, start
			continue
		}
		if err := m.augment(ctx, donations, owners, start); err != nil {
			return err
		}
	}
	return nil
}

func (m proxyMatcher) canAssign(ctx context.Context, p int, row *rawRequest) (bool, error) {
	if m.bindings[p].Claimed || !proxyUsageMatches(&m.rows[p], row) {
		return false, nil
	}
	ok, err := m.compatible(ctx, p, row)
	return ok && !m.bindings[p].Claimed, err
}

func (m proxyMatcher) augment(ctx context.Context, donations []proxyDonation, owners map[int]int, start int) error {
	queue := []int{start}
	parent := make(map[int]int)
	for head := 0; head < len(queue); head++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		i := queue[head]
		row := &m.rows[donations[i].donor]
		for _, p := range m.proxies[proxyKey(row)] {
			if _, seen := parent[p]; seen || owners[p] < 0 {
				continue
			}
			ok, err := m.canAssign(ctx, p, row)
			if err != nil {
				return err
			}
			if !ok {
				continue
			}
			parent[p] = i
			if next, used := owners[p]; used {
				queue = append(queue, next)
				continue
			}
			for {
				donor := parent[p]
				owners[p] = donor
				p, donations[donor].proxy = donations[donor].proxy, p
				if donor == start {
					return nil
				}
			}
		}
	}
	// No additional proxy exists. Preserve the CCS duplicate filter and
	// its original alias donation for this unmatched row.
	return nil
}

func successfulProxy(row *rawRequest) bool {
	return row.DataSource == "proxy" && row.StatusCode != nil && *row.StatusCode >= 200 && *row.StatusCode < 300
}

func matchProxyRows(ctx context.Context, snap *history.ReadSnapshot, rows []rawRequest, valid []int) (proxyIndex, error) {
	m := proxyMatcher{
		snap: snap, rows: rows, proxies: make(map[proxyFingerprint][]int),
		declared: make(map[history.EventAlias]int), bindings: make(map[int]history.ClaudeProxyBinding),
	}
	for _, i := range valid {
		row := &rows[i]
		if successfulProxy(row) {
			key := proxyKey(row)
			m.proxies[key] = append(m.proxies[key], i)
			if row.AppType == "claude" {
				for _, a := range sessionRowAliases(model.ClaudeCode, row) {
					m.declared[a] = i
				}
			}
		}
	}
	index := proxyIndex{duplicates: make([]bool, len(rows)), inherited: make(map[int][]history.EventAlias), session: make(map[int]proxySession)}
	legacy, err := m.legacyOwners(ctx, valid, &index)
	if err != nil {
		return proxyIndex{}, err
	}
	type claim struct {
		proxy int
		value string
	}
	seen := make(map[claim]bool)
	var donations []proxyDonation
	for pos, i := range valid {
		row := &rows[i]
		if !history.CCSSessionSource(row.DataSource) || len(m.proxies[proxyKey(row)]) == 0 {
			continue
		}
		app, _ := mapApp(row.AppType)
		aliases := sessionRowAliases(app, row)
		p, duplicate, fixed, err := m.selectProxy(ctx, row, aliases, legacy[i])
		if err != nil {
			return proxyIndex{}, err
		}
		index.duplicates[i] = duplicate
		if p < 0 {
			continue
		}
		for _, a := range aliases {
			key := claim{p, a.Value}
			if !seen[key] {
				seen[key] = true
				donations = append(donations, proxyDonation{donor: i, proxy: p, alias: a, fixed: fixed, write: pos})
			}
		}
	}
	if err := m.distribute(ctx, donations); err != nil {
		return proxyIndex{}, err
	}
	if err := m.reconcile(ctx, donations, index.legacyGroups); err != nil {
		return proxyIndex{}, err
	}
	for _, d := range donations {
		index.inherited[d.proxy] = append(index.inherited[d.proxy], d.alias)
		if old := legacy[d.donor] != ""; old || len(index.inherited[d.proxy]) == 1 {
			index.session[d.proxy] = proxySession{write: d.write, legacy: old, previous: d.previous}
		}
	}
	return index, nil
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

func cacheCreationCompatible(proxy, session *rawRequest) bool {
	return proxy.CacheCreationTokens == session.CacheCreationTokens ||
		(session.CacheCreationTokens == 0 && session.DataSource != "proxy") ||
		(proxy.CacheCreationTokens == 0 && proxy.InputTokenSemantics == inputTokenSemanticsLegacy && session.DataSource == "codex_session")
}
