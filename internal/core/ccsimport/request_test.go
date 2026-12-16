package ccsimport

import (
	"math"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/ywltby/tokenscope/internal/core/history"
	"github.com/ywltby/tokenscope/internal/core/model"
)

func testProxyIndex(t *testing.T, rows []rawRequest) proxyIndex {
	t.Helper()
	valid := make([]int, len(rows))
	for i := range rows {
		valid[i] = i
	}
	index, err := matchProxyRows(t.Context(), nil, rows, valid)
	if err != nil {
		t.Fatal(err)
	}
	return index
}

func TestCCSRequestWriteExactMonetaryEvidenceAndIdentity(t *testing.T) {
	row := requestTestRaw("session:msg", "session_log", 253402207200)
	row.Model = " Provider/Claude_Opus-4.7 "
	row.SessionID, row.PricingModel = requestTestPtr("s"), requestTestPtr(" Route:Pricing ")
	row.TotalCostUSD = requestTestPtr("  12144.004567890123456789  ")
	row.InputTokens, row.OutputTokens, row.CacheReadTokens, row.CacheCreationTokens = 1, 2, 7, 9
	row.InputTokenSemantics = 1
	w, err := requestWrite(model.ClaudeCode, &row, "ccs")
	if err != nil {
		t.Fatal(err)
	}
	if w.EventKey != "ccs|claude|session_log|session:msg" || w.App != model.ClaudeCode || w.TS.Unix() != 253402207200 ||
		w.TS.Nanosecond() != 0 || !w.TS.Equal(w.ObservedAt) || w.Precedence != history.CcsImport || w.SourceFile != "" ||
		w.ModelRaw != row.Model || w.ModelIdentity != "provider/claudeopus47" || w.RecordID == nil || *w.RecordID != "msg" ||
		w.SessionID == nil || *w.SessionID != "s" || w.ProjectKey != nil || w.SessionInitialCWD != nil || w.EventCWD != nil ||
		w.Tokens != (model.TokenCounts{Input: 1, Output: 2, CacheRead: 7, CacheWrite: 9}) {
		t.Fatalf("unexpected request write: %+v", w)
	}
	if len(w.Aliases) != 1 || w.Aliases[0] != (history.EventAlias{App: model.ClaudeCode, Scheme: "claude-message", Value: "s|msg"}) {
		t.Fatalf("incorrect native evidence: %+v", w.Aliases)
	}
	if len(w.Origins) != 1 {
		t.Fatalf("wrong import origins: %+v", w.Origins)
	}
	origin := w.Origins[0]
	if origin.Kind != "ccs_request" || origin.Key != w.EventKey || origin.App != w.App || origin.ImportRunID != nil ||
		origin.ParserRevision != history.ParserRevision || origin.SourceModelRaw == nil || *origin.SourceModelRaw != row.Model ||
		origin.PricingModel == nil || *origin.PricingModel != " Route:Pricing " || !origin.TSPrecisionSeconds ||
		origin.SourceCostUSD == nil || origin.SourceCostUSD.String() != "12144.004567890123456789" {
		t.Fatalf("incorrect exact origin evidence: %+v", origin)
	}
	*row.SessionID = "changed"
	*row.PricingModel = "changed"
	if *w.SessionID != "s" || *origin.PricingModel != " Route:Pricing " {
		t.Fatal("staged evidence retained mutable wire pointer")
	}
	for raw, want := range map[string]string{
		"0.1234567890123456789": "0.1234567890123456789", "0.1234567890123456790": "0.123456789012345679",
	} {
		got := parseSourceCost(&raw)
		if got == nil || got.String() != want {
			t.Fatalf("cost %s became %v", raw, got)
		}
	}
	subnormal := "5e-324"
	got := parseSourceCost(&subnormal)
	if got == nil || got.MSBExp10() != -324 {
		t.Fatalf("legacy finite subnormal was lost: %v", got)
	}
	for _, invalid := range []string{"", "1_000", "nan", "inf", "1e-325", "not an amount"} {
		if got := parseSourceCost(&invalid); got != nil {
			t.Errorf("malformed cost %q fabricated evidence %s", invalid, got)
		}
	}
	if parseSourceCost(nil) != nil {
		t.Fatal("absent cost fabricated evidence")
	}
}

func TestCCSRequestValidationAndApplicationBoundaries(t *testing.T) {
	if app, ok := mapApp("claude"); !ok || app != model.ClaudeCode {
		t.Fatalf("Claude mapping = %q/%t", app, ok)
	}
	for _, s := range []string{"Claude", "claude-desktop", "gemini", "codex", "workbuddy", "antigravity-cli", ""} {
		if _, ok := mapApp(s); ok {
			t.Errorf("unsupported application %q entered import", s)
		}
	}
	for _, tc := range []struct {
		edit func(*rawRequest)
		want string
	}{
		{func(r *rawRequest) { r.RequestID, r.CreatedAt = nil, 0 }, "request_id 为空"},
		{func(r *rawRequest) { r.RequestID = requestTestPtr("") }, "request_id 为空"},
		{func(r *rawRequest) { r.CreatedAt, r.InputTokenSemantics = 0, 10 }, "created_at 非法"},
		{func(r *rawRequest) { r.CreatedAt = -1 }, "created_at 非法"},
		{func(r *rawRequest) { r.InputTokenSemantics, r.Model = 10, "" }, "未知的 input_token_semantics"},
		{func(r *rawRequest) { r.Model, r.InputTokens = " \t ", -1 }, "模型名为空"},
		{func(r *rawRequest) { r.InputTokens = -1 }, "input_tokens 为负"},
		{func(r *rawRequest) { r.OutputTokens = -1 }, "output_tokens 为负"},
		{func(r *rawRequest) { r.CacheReadTokens = -1 }, "cache_read_tokens 为负"},
		{func(r *rawRequest) { r.CacheCreationTokens = -1 }, "cache_creation_tokens 为负"},
		{func(r *rawRequest) { r.CreatedAt = 253402207201 }, "created_at 无法解释为时间戳"},
		{func(r *rawRequest) { r.CreatedAt = math.MaxInt64 }, "created_at 无法解释为时间戳"},
	} {
		row := requestTestRaw("id", "proxy", 1790000000)
		tc.edit(&row)
		_, err := requestWrite(model.ClaudeCode, &row, "ccs")
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("malformed row error = %v, want %q", err, tc.want)
		}
	}
	row := requestTestRaw("session:", "proxy", 1790000000)
	row.SessionID = requestTestPtr("")
	w, err := requestWrite(model.ClaudeCode, &row, "ccs")
	if err != nil || w.RecordID == nil || *w.RecordID != "" || w.SessionID != nil || len(w.Aliases) != 0 {
		t.Errorf("empty suffix improperly guessed identity: %+v, %v", w, err)
	}
}

func TestCCSProxyWindowInclusiveAndExtremesDoNotDonateAliases(t *testing.T) {
	for _, tc := range []struct {
		p, s int64
		want bool
	}{
		{1000, 1600, true}, {1600, 1000, true},
		{1000, 1601, false}, {1601, 1000, false},
		{math.MinInt64, math.MaxInt64, false}, {math.MaxInt64, math.MinInt64, false},
		{math.MinInt64 + 1, 1, false}, {1, math.MinInt64 + 1, false},
		{math.MinInt64, math.MinInt64 + 600, true},
		{math.MaxInt64 - 600, math.MaxInt64, true},
	} {
		proxy := requestTestRaw("p", "proxy", tc.p)
		session := requestTestRaw("session:msg", "session_log", tc.s)
		session.SessionID = requestTestPtr("s")
		index := testProxyIndex(t, []rawRequest{proxy, session})
		w := history.EventWrite{App: model.ClaudeCode}
		index.inheritAliases(0, &w)
		if index.isDuplicateSessionRow(0) || index.isDuplicateSessionRow(1) != tc.want || (len(w.Aliases) == 1) != tc.want {
			t.Errorf("proxy=%d session=%d duplicate=%t, inherited=%+v, want %t",
				tc.p, tc.s, index.isDuplicateSessionRow(1), w.Aliases, tc.want)
		}
	}
}

func TestCCSProxyAliasRetentionFirstMatchAndCCSCompatibility(t *testing.T) {
	pBad := requestTestRaw("failed", "proxy", 1000)
	pBad.StatusCode = requestTestPtr(int64(300))
	pOne := requestTestRaw("first", "proxy", 1001)
	pOne.StatusCode = requestTestPtr(int64(299))
	pOne.Model = "M"
	pOne.CacheCreationTokens = 8
	pTwo := requestTestRaw("second", "proxy", 1000)
	pTwo.StatusCode = requestTestPtr(int64(200))
	pTwo.Model = "unknown"
	a := requestTestRaw("session:a", "session_log", 1000)
	a.SessionID = requestTestPtr("s")
	b := a
	b.RequestID = requestTestPtr("session:b")
	aSpecial := a
	aSpecial.Model = "different"
	badSource := a
	badSource.DataSource = "elsewhere"
	differentBucket := a
	differentBucket.CacheReadTokens++
	crossApp := a
	crossApp.AppType = "claude-desktop"
	index := testProxyIndex(t, []rawRequest{pBad, pOne, pTwo, a, b, a, aSpecial, badSource, differentBucket, crossApp})
	wantDup := []bool{false, false, false, true, true, true, true, false, false, false}
	for i, want := range wantDup {
		if got := index.isDuplicateSessionRow(i); got != want {
			t.Errorf("is duplicate row[%d] = %t, want %t", i, got, want)
		}
	}
	alias := func(v string) history.EventAlias {
		return history.EventAlias{App: model.ClaudeCode, Scheme: "claude-message", Value: v}
	}
	one := history.EventWrite{App: model.ClaudeCode, Aliases: []history.EventAlias{alias("s|a")}}
	two := history.EventWrite{App: model.ClaudeCode}
	index.inheritAliases(1, &one)
	index.inheritAliases(2, &two)
	if !reflect.DeepEqual(one.Aliases, []history.EventAlias{alias("s|a"), alias("s|b")}) ||
		!reflect.DeepEqual(two.Aliases, []history.EventAlias{alias("s|a")}) {
		t.Fatalf("ordered inheritance or exact dedup broke: %+v and %+v", one.Aliases, two.Aliases)
	}
}

// Message 0 can use only P0. Each other message can use P(k-1) or Pk,
// so there is exactly one complete matching, even with both orders shuffled.
func TestCCSUniqueProxyChain(t *testing.T) {
	permutations := func(n int, run func([]int)) {
		order := make([]int, n)
		for i := range order {
			order[i] = i
		}
		var visit func(int)
		visit = func(i int) {
			if i == n {
				run(order)
				return
			}
			for j := i; j < n; j++ {
				order[i], order[j] = order[j], order[i]
				visit(i + 1)
				order[i], order[j] = order[j], order[i]
			}
		}
		visit(0)
	}
	for n := 2; n <= 4; n++ {
		permutations(n, func(proxies []int) {
			permutations(n, func(messages []int) {
				rows := make([]rawRequest, n*2)
				for i, k := range proxies {
					rows[i] = requestTestRaw("p"+strconv.Itoa(k), "proxy", int64(1800000100+550*k))
				}
				for i, k := range messages {
					rows[n+i] = requestTestRaw("session:"+strconv.Itoa(k), "session_log", int64(1800000000+550*k))
					rows[n+i].SessionID = requestTestPtr("s")
				}
				index := testProxyIndex(t, rows)
				for i, k := range proxies {
					got := index.inherited[i]
					if !index.isDuplicateSessionRow(n+i) || len(got) != 1 || got[0].Value != "s|"+strconv.Itoa(k) {
						t.Fatalf("proxies=%v messages=%v inherited=%v", proxies, messages, index.inherited)
					}
				}
			})
		})
	}
}

func TestCCSUniqueProxyComponent(t *testing.T) {
	// Exhaust every connected graph of three messages and up to four
	// candidate proxies. Count all distinct assignments independently.
	donors, proxies := []int{0, 1, 2}, []int{0, 1, 2, 3}
	for mask := 0; mask < 1<<12; mask++ {
		a, b, c := mask&15, (mask>>4)&15, (mask>>8)&15
		if a&(b|c) == 0 || b&(a|c) == 0 || c&(a|b) == 0 {
			continue
		}
		matches := func(i, p int) bool { return mask&(1<<(4*i+p)) != 0 }
		count := 0
		var want map[int]int
		for _, x := range proxies {
			for _, y := range proxies {
				for _, z := range proxies {
					if x != y && y != z && x != z && matches(0, x) && matches(1, y) && matches(2, z) {
						count++
						want = map[int]int{0: x, 1: y, 2: z}
					}
				}
			}
		}
		if count != 1 {
			want = nil
		}
		got, err := uniqueProxyComponent(t.Context(), 0, donors, proxies, make(map[int]bool), matches)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("edges=%04b/%04b/%04b solutions=%d want=%v got=%v err=%v", a, b, c, count, want, got, err)
		}
	}
	// A tied pair in another session/time window cannot veto a unique pair.
	edges := []int{1, 3, 12, 12}
	seen := make(map[int]bool)
	got, err := uniqueProxyComponent(t.Context(), 0, []int{0, 1, 2, 3}, proxies, seen, func(i, p int) bool { return edges[i]&(1<<p) != 0 })
	if err != nil || !reflect.DeepEqual(got, map[int]int{0: 0, 1: 1}) || seen[2] || seen[3] {
		t.Fatalf("unrelated tie: assignment=%v seen=%v err=%v", got, seen, err)
	}
}

func TestCCSLegacyFreshInputAndCodexAliasesRemainSeparate(t *testing.T) {
	for _, tc := range []struct {
		app                       string
		sem                       int64
		input, read, create, want uint64
	}{
		{"claude", 0, 1, 50, 60, 1}, {"claude", 1, 1, 50, 60, 1},
		{"codex", 0, 110, 10, 40, 100}, {"codex", 1, 110, 10, 40, 60}, {"codex", 2, 110, 10, 40, 110},
		{"gemini", 1, 10, 9, 2, 10}, {"grokbuild", 1, 100, math.MaxUint64, 1, 100},
		{"grokbuild", 0, 100, 500, 0, 100},
	} {
		if got := freshInput(tc.app, tc.sem, tc.input, tc.read, tc.create); got != tc.want {
			t.Errorf("fresh input for %+v = %d", tc, got)
		}
	}
	proxy := requestTestRaw("p", "proxy", 1000)
	proxy.AppType, proxy.Model = "codex", "original"
	proxy.InputTokens, proxy.OutputTokens, proxy.CacheReadTokens = 110, 30, 10
	session := proxy
	session.DataSource, session.CacheCreationTokens, session.InputTokenSemantics = "codex_session", 40, 2
	session.SessionID = requestTestPtr("s")
	index := testProxyIndex(t, []rawRequest{proxy, session})
	got := sessionRowAliases(model.Codex, &session)
	if !index.isDuplicateSessionRow(1) || !reflect.DeepEqual(got, []history.EventAlias{{App: model.Codex, Scheme: "codex-usage", Value: "s|original|110|30|40|10"}}) {
		t.Fatalf("old Codex equivalence wrong: %v, %+v", index.isDuplicateSessionRow(1), got)
	}
	write := history.EventWrite{App: model.Codex}
	index.inheritAliases(0, &write)
	if len(write.Aliases) != 0 {
		t.Fatalf("unsupported application entered staged import: %+v", write.Aliases)
	}
}

func requestTestRaw(id, source string, timestamp int64) rawRequest {
	return rawRequest{
		RequestID: requestTestPtr(id), AppType: "claude", Model: "m",
		InputTokens: 1, OutputTokens: 2, CacheReadTokens: 3,
		CreatedAt: timestamp, DataSource: source, StatusCode: requestTestPtr(int64(200)),
	}
}

func requestTestPtr[T any](v T) *T { return &v }
