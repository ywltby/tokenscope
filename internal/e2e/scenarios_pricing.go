package e2e

import (
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ywltby/tokenscope/internal/core/modelsdev"
	"github.com/ywltby/tokenscope/internal/core/openrouter"
)

type businessPriceProbe struct {
	Name, Model, Stamp string
	Contains, Absent   []string
}

var businessMoneyLabel = regexp.MustCompile("^-?\\$[0-9]+(?:\\.[0-9]+)?(?:e[+-][0-9]+)?$")

func businessExactCost(s *Session, probe businessPriceProbe) ([]string, error) {
	row, err := businessFindRow(s, "Request details", probe.Name, func(r businessTableRow) bool {
		return slices.Contains(r.Text, probe.Model) &&
			slices.ContainsFunc(r.Text, func(label string) bool {
				return strings.HasPrefix(strings.Replace(label, " ", "T", 1), probe.Stamp)
			})
	})
	if err != nil {
		return nil, err
	}
	button, err := businessButtonIn(s, row.Node, func(n Node) bool {
		return n.Role == "button" && businessMoneyLabel.MatchString(n.Label)
	})
	if err != nil {
		return nil, err
	}
	if err = s.Client.Act(s.Case.Ctx, s.Window, button.ID, "press", nil); err != nil {
		return nil, err
	}
	labels, err := businessWaitPopover(s, "Row cost", probe.Contains)
	if err != nil {
		return labels, fmt.Errorf("%s: %w", probe.Name, err)
	}
	for _, label := range probe.Absent {
		if slices.ContainsFunc(labels, func(s string) bool { return strings.Contains(s, label) }) {
			return labels, fmt.Errorf("%s: unexpected %q in %v", probe.Name, label, labels)
		}
	}
	return labels, nil
}

// A virtual list may continue scrolling between reading the tree and
// dispatching an action. Press the visible button by ID within the chosen
// row. Another row can have the same rounded amount at the old point.
func businessButtonIn(s *Session, row Node, want func(Node) bool) (Node, error) {
	nodes, err := s.Tree()
	if err != nil {
		return Node{}, err
	}
	index := businessNodesByID(nodes)
	for _, n := range nodes {
		if want(n) && businessUnder(n, row.ID, index) && uiVisible(n) &&
			n.ID != "" && n.Supports("press") && !slices.Contains(n.States, "disabled") {
			return n, nil
		}
	}
	return Node{}, fmt.Errorf("no matching interactive child of row %q (%s)", row.Label, row.ID)
}

func businessWaitPopover(s *Session, title string, required []string) ([]string, error) {
	var labels []string
	err := uiEventually(s.Case.Ctx, 6*time.Second, "native anchored panel "+title, func() (bool, error) {
		nodes, err := s.Tree()
		if err != nil {
			return false, err
		}
		index := businessNodesByID(nodes)
		// A help panel may announce its name on the inner scrolling group
		// while a cost panel names the native popover itself.
		for _, p := range nodes {
			if p.Label != title || p.Role == "text" || p.Role == "button" || !uiVisible(p) {
				continue
			}
			var observed []string
			for _, n := range nodes {
				if n.Label != "" && businessUnder(n, p.ID, index) {
					observed = append(observed, n.Label)
				}
			}
			if len(observed) > len(labels) {
				labels = observed
			}
			if len(observed) != 0 && businessContainsLabels(observed, required) {
				labels = observed
				return true, nil
			}
		}
		return false, nil
	})
	if err != nil {
		return labels, fmt.Errorf("%w (need %v, saw %v)", err, required, labels)
	}
	return labels, nil
}

func businessContainsLabels(have, need []string) bool {
	for _, label := range need {
		if !slices.Contains(have, label) {
			return false
		}
	}
	return true
}

func businessCostClose(s *Session) error {
	if err := s.Key("Escape"); err != nil {
		return err
	}
	return s.WaitGone("Row cost")
}

func businessMetricCost(s *Session, expectedLabel string) (Node, error) {
	var observed Node
	err := uiEventually(s.Case.Ctx, 8*time.Second, "hero cost state "+expectedLabel, func() (bool, error) {
		nodes, err := s.Tree()
		if err != nil {
			return false, err
		}
		var ok bool
		observed, ok = uiMetric(nodes, "Estimated cost")
		if !ok || observed.Role != "button" {
			return false, nil
		}
		if expectedLabel == "$" {
			return strings.HasPrefix(observed.Label, "$"), nil
		}
		return observed.Label == expectedLabel, nil
	})
	return observed, err
}

func businessSnapshotHashes(data string) ([2]string, error) {
	var hashes [2]string
	var err error
	models := filepath.Join(data, "pricing-modelsdev.json")
	router := filepath.Join(data, "pricing-openrouter.json")
	for i, path := range []string{models, router} {
		hashes[i], err = businessFileHash(path)
		if err != nil {
			return hashes, err
		}
	}
	if raw, e := os.ReadFile(models); e != nil {
		return hashes, e
	} else if snap, e := modelsdev.ParseSnapshot(raw); e != nil || len(snap.Entries) != 3 {
		return hashes, fmt.Errorf("real models.dev snapshot, expected three price entries: %v", e)
	}
	if raw, e := os.ReadFile(router); e != nil {
		return hashes, e
	} else if snap, e := openrouter.ParseSnapshot(raw); e != nil || len(snap.Entries) != 3 {
		return hashes, fmt.Errorf("real OpenRouter snapshot, expected three price entries: %v", e)
	}
	return hashes, nil
}

func businessWaitNotice(s *Session, fragment string) (Node, error) {
	var found Node
	var expanding string
	err := uiEventually(s.Case.Ctx, 8*time.Second, "find "+fragment, func() (bool, error) {
		nodes, err := s.Tree()
		if err != nil {
			return false, err
		}
		// A higher-severity source warning can replace the headline. Only
		// accept text inside the notice bar, never a matching table cell.
		var expand Node
		for _, bar := range nodes {
			if !uiVisible(bar) || (bar.Role != "status" && bar.Role != "alert") {
				continue
			}
			if strings.Contains(bar.Label, fragment) {
				found = bar
				return true, nil
			}
			for _, item := range nodes {
				if item.Parent != bar.ID || !uiVisible(item) {
					continue
				}
				if item.Role == "text" && strings.Contains(item.Label, fragment) {
					found = item
					return true, nil
				}
				if item.Label == "Expand notices" && item.Supports("press") {
					expand = item
				}
			}
		}
		if expand.ID != "" && expand.ID != expanding {
			expanding = expand.ID
			return false, s.Client.Act(s.Case.Ctx, s.Window, expand.ID, "press", nil)
		}
		if expand.ID == "" {
			expanding = ""
		}
		return false, nil
	})
	return found, err
}

func businessPricing(c *Case) error {
	if err := businessPricingRulesCase(c); err != nil {
		return err
	}
	if err := c.Subcase("cost-coverage", businessPricingCoverage); err != nil {
		return err
	}

	if err := c.Subcase("status-recovery", businessPricingStatus); err != nil {
		return err
	}
	return c.Subcase("large-table", businessLargePricing)
}

func businessPricingCoverage(c *Case) (err error) {
	defer businessFailureEvidence(c, &err)
	if err = uiSeed(c, nil); err != nil {
		return err
	}
	cases := []struct {
		model, rate string
		output      int
		want        string
		details     []string
	}{
		{"uncovered", "output=2", 0, "Unknown", []string{"Unpriced tokens: 7", "Input (excluding cache) 7 · Unknown"}},
		{"free", "input=0", 0, "$0.00", []string{"Input (excluding cache) · 7 × $0.00 / M = $0.00"}},
		{"partial", "output=2", 3, "$0.000006", []string{"Unpriced tokens: 7", "Input (excluding cache) 7 · Unknown", "Output · 3 × $2 / M = $0.000006"}},
	}
	var prices strings.Builder
	for _, tc := range cases {
		fmt.Fprintf(&prices, "[[model]]\nprefix=%q\n%s\n", tc.model, tc.rate)
		if err = uiClaudeUsageEvent(uiDefaultClaude(c), "coverage", tc.model, tc.model, time.Now().Add(-time.Minute), map[string]int{"input_tokens": 7, "output_tokens": tc.output}); err != nil {
			return err
		}
	}
	if err = os.WriteFile(filepath.Join(c.Data, "pricing.toml"), []byte(prices.String()), 0600); err != nil {
		return err
	}
	s, err := c.Start()
	if err != nil {
		return err
	}
	if err = uiWaitRequests(s, 3, 12*time.Second); err != nil {
		return err
	}
	if err = businessGroupBy(s, "By model", "Usage by model"); err != nil {
		return err
	}
	if _, err = businessMetricCost(s, "$0.000006"); err != nil {
		return err
	}
	for _, tc := range cases {
		row, err := businessGroup(s, tc.model, 1)
		if err != nil {
			return err
		}
		if !slices.Contains(row.Text, tc.want) {
			return fmt.Errorf("%s group wants %s, got %v", tc.model, tc.want, row.Text)
		}
	}
	for _, tc := range cases {
		row, err := businessFindRow(s, "Request details", tc.model, func(r businessTableRow) bool { return slices.Contains(r.Text, tc.model) })
		if err != nil {
			return err
		}
		btn, err := businessButtonIn(s, row.Node, func(n Node) bool { return n.Role == "button" && n.Label == tc.want })
		if err != nil {
			return fmt.Errorf("%s: want %s, got %v: %w", tc.model, tc.want, row.Text, err)
		}
		if err = s.Client.Act(c.Ctx, s.Window, btn.ID, "press", nil); err != nil {
			return err
		}
		labels, err := businessWaitPopover(s, "Row cost", tc.details)
		c.Record("coverage_"+tc.model, labels)
		if err != nil {
			return err
		}
		if err = s.Capture("cost-" + tc.model); err != nil {
			return err
		}
		if err = businessCostClose(s); err != nil {
			return err
		}
	}
	c.check("request_coverage_consistent", true, "Verified unknown, explicit zero and partial costs in the model groups, individual requests and exact fee breakdowns.")
	return uiClose(s)
}

func businessPricingRulesCase(c *Case) (err error) {
	defer businessFailureEvidence(c, &err)
	if err := uiSeed(c, nil); err != nil {
		return err
	}
	if err := writePricingFixture(c.Root); err != nil {
		return err
	}
	f := newBusinessPricingFixture()
	defer f.server.Close()
	f.failOpenRouter.Store(true)
	env := map[string]string{"TOKENSCOPE_ACCEPTANCE_PRICING_BASE": f.server.URL, "HTTPS_PROXY": "http://127.0.0.1:1", "NO_PROXY": "example.invalid"}
	s, err := c.Start(env)
	if err != nil {
		return err
	}
	if err = uiWaitRequests(s, 19, 15*time.Second); err != nil {
		return err
	}
	const missing = "No usable pricing. Sync online to estimate cost."
	if _, err = businessWaitNotice(s, missing); err != nil {
		return err
	}
	if _, err = businessMetricCost(s, "Unknown"); err != nil {
		return err
	}
	for _, file := range []string{"pricing.toml", "pricing-modelsdev.json", "pricing-openrouter.json"} {
		if _, err = os.Stat(filepath.Join(c.Data, file)); !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("first run already has %s: %v", file, err)
		}
	}
	c.check("first_run_banner_without_snapshots", true, "无本地价表或快照时实窗显示缺少价格提示，费用是 Unknown 而非零")
	if err = businessProxyModes(s); err != nil {
		return err
	}
	if err = businessGoSettings(s, "Pricing"); err != nil {
		return err
	}
	if err = businessPress(s, "Sync prices"); err != nil {
		return err
	}
	const partial = "Some price sources did not sync. Available prices are still used."
	if _, err = businessWaitNotice(s, partial); err != nil {
		return err
	}
	modelRaw, err := os.ReadFile(filepath.Join(c.Data, "pricing-modelsdev.json"))
	if err != nil {
		return err
	}
	modelSnap, err := modelsdev.ParseSnapshot(modelRaw)
	if err != nil {
		return err
	}
	if err = businessCheck(c, "single_source_failure_is_partial",
		f.modelsHits.Load() == 1 && f.routerHits.Load() == 1 && len(modelSnap.Entries) == 3 && modelSnap.SyncedAt != "",
		"隔离回环实际收到两源请求，仅 models.dev 快照落盘，实窗显示部分同步提示"); err != nil {
		return err
	}
	if _, err = os.Stat(filepath.Join(c.Data, "pricing-openrouter.json")); !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("failed OpenRouter response produced a snapshot: %v", err)
	}
	f.failOpenRouter.Store(false)
	// The retry lives on the actual failure notice, not the ordinary sync button.
	if err = businessPress(s, "Retry"); err != nil {
		return err
	}
	if err = uiEventually(c.Ctx, 12*time.Second, "both online snapshots after retry", func() (bool, error) {
		_, statErr := os.Stat(filepath.Join(c.Data, "pricing-openrouter.json"))
		return statErr == nil && f.modelsHits.Load() == 2 && f.routerHits.Load() == 2, nil
	}); err != nil {
		return err
	}
	if err = s.WaitGone(partial); err != nil {
		return err
	}
	c.Prove("partial_sync_exposes_actionable_retry", "一个真实回环价格源返回 503，另一个有效快照保留，点击失败横幅的 Retry 后两源均落盘，横幅消失")
	c.check("manual_sync_both_sources", true, "显式点击同步及重试分别访问两个回环端点，最终两份真实快照落盘")

	if err = businessGoSummary(s); err != nil {
		return err
	}
	if err = businessGroupBy(s, "By model", "Usage by model"); err != nil {
		return err
	}
	beforeCost, err := businessMetricCost(s, "$")
	if err != nil {
		return err
	}
	if err = businessClick(s, beforeCost); err != nil {
		return err
	}
	scope, err := businessWaitPopover(s, "Current scope", []string{"Current scope"})
	if err != nil {
		return err
	}
	if len(scope) < 2 || scope[0] != "Current scope" || !businessMoneyLabel.MatchString(scope[1]) ||
		slices.ContainsFunc(scope, func(label string) bool { return strings.Contains(label, "†") }) {
		return fmt.Errorf("scope cost should be isolated from explanatory copy and footnotes: %v", scope)
	}
	if err = s.Key("Escape"); err != nil {
		return err
	}
	opus, err := businessGroup(s, "Claude Opus 5.5", 6)
	if err != nil {
		return err
	}
	amount, err := businessButtonIn(s, opus.Node, func(n Node) bool {
		return n.Role == "button" && businessMoneyLabel.MatchString(n.Label)
	})
	if err != nil {
		return err
	}
	// Scope the native action to the button ID, rather than reusing a
	// point that scrollIntoView can move on the next live layout.
	if err = s.Client.Act(c.Ctx, s.Window, amount.ID, "press", nil); err != nil {
		return err
	}
	if _, err = businessWaitPopover(s, "Row cost", []string{"Row cost"}); err != nil {
		return err
	}
	if chip, err := s.Has("Clear drilldown"); err != nil || chip {
		return fmt.Errorf("aggregate cost button must not drill its parent row: chip=%v, %v", chip, err)
	}
	if err = businessCostClose(s); err != nil {
		return err
	}
	c.Prove("cost_display_consolidation", "部分定价实窗的当前范围费用只有一个金额按钮，精确范围与未定价说明移入无 † 的浮层")
	local := filepath.Join(c.Data, "pricing.toml")
	if err = writeBusinessFixtureFile(local, []byte(businessPricingRules)); err != nil {
		return err
	}
	if err = businessPress(s, "Refresh"); err != nil {
		return err
	}
	probes := []businessPriceProbe{
		{"segment-272000", "gpt-5.6", "2026-10-08T01:00", []string{"Through 272K", "Input (excluding cache) · 272000 × $4 / M = $1.088", "Output · 20 × $20 / M = $0.0004", "$1.0884"}, []string{"Over 272K"}},
		{"segment-272001", "gpt-5.6", "2026-10-08T01:01", []string{"Over 272K", "Input (excluding cache) · 272001 × $8 / M = $2.176008", "Output · 20 × $30 / M = $0.0006", "$2.176608"}, []string{"Through 272K"}},
		{"official-first", "claude-opus-5-5", "2026-10-06T01:00", []string{"anthropic/claude-opus-5.5 · models.dev", "Official channel reference price", "Input (excluding cache) · 1200 × $5 / M = $0.006", "Output · 640 × $25 / M = $0.016", "Cache write · 100 × $6.25 / M = $0.000625", "Cache hit · 3000 × $0.5 / M = $0.0015", "$0.024125"}, []string{"external/claude-opus-5-5 · external", "incomplete/claude-opus-5-5", "No confirmed official channel", "highest_partial_cost", " × $999"}},
		{"highest-complete", "highest-fallback-probe", "2026-10-06T01:00", []string{"external/highest-fallback-probe · external", "No confirmed official channel; estimated using the highest cost.", "Cache hit · Same as input", "Cache hit · 3000 × $12 / M = $0.036", "$0.0738"}, []string{"Official channel reference price", "highest_complete_cost", " × $999"}},
		{"schedule-peak", "schedule-only-probe", "2026-10-08T01:00", []string{"B2 peak", "Asia/Shanghai", "Input (excluding cache) · 1000 × $12 / M = $0.012", "Output · 100 × $35 / M = $0.0035", "$0.015535"}, []string{"B2 off-peak"}},
		{"schedule-off-peak", "schedule-only-probe", "2026-10-08T17:00", []string{"B2 off-peak", "Asia/Shanghai", "Input (excluding cache) · 1000 × $2 / M = $0.002", "Output · 100 × $10 / M = $0.001", "$0.003035"}, []string{"B2 peak"}},
	}
	exact := make(map[string][]string)
	for _, probe := range probes {
		labels, err := businessExactCost(s, probe)
		exact[probe.Name] = labels
		c.Record("exact_request_formulas", exact)
		if err != nil {
			return err
		}
		if probe.Name == "highest-complete" {
			if !slices.ContainsFunc(labels, func(label string) bool { return strings.Contains(label, "incomplete/highest-fallback-probe") }) {
				return fmt.Errorf("missing actual excluded incomplete candidate: %v", labels)
			}
			if err = s.Capture("pricing-breakdown"); err != nil {
				return err
			}
		}
		if err = businessCostClose(s); err != nil {
			return err
		}
	}
	c.check("segment_boundary_272000_272001", true, "相邻 token 数匹配两个不同费率，逐式核验 $1.0884 与 $2.176608")
	c.check("official_channel_precedes_expensive_complete_resellers", true, "Claude 实窗逐桶核验官方 $0.024125；官方写档估算仍优先于更贵且完整的外置候选，非官方不误报为缺价排除")
	c.check("candidate_highest_without_cross_source_mix", true, "整个外部完整候选胜出，没有逐桶拼接在线价")
	c.check("same_as_input_and_excluded_incomplete_in_tooltip", true, "真实浮层显式提示同输入价，排除仅给 $999 输入价的候选")
	c.check("schedule_by_event_time", true, "同模型按具体请求时刻选峰谷，精确显示 $0.015535 与 $0.003035")
	c.Prove("cost_cell_layout_not_concatenated", "真实明细成本按钮只显示金额，表行不做下钻；单独浮层呈现精确总额及每桶十进制公式")
	if err = businessGoSettings(s, "Pricing"); err != nil {
		return err
	}
	if err = businessPress(s, "Refresh"); err != nil {
		return err
	}
	if err = businessInspectPricingRules(s); err != nil {
		return err
	}

	if err = businessMoveFixture(c.Ctx, local, filepath.Join(c.Root, "held-pricing.toml")); err != nil {
		return err
	}
	if err = businessGoSummary(s); err != nil {
		return err
	}
	if err = businessPress(s, "Refresh"); err != nil {
		return err
	}
	cost, err := businessMetricCost(s, beforeCost.Label)
	if err != nil {
		return err
	}
	hash, err := businessSnapshotHashes(c.Data)
	if err != nil {
		return err
	}
	f.offline.Store(true)
	modelHits, routerHits := f.modelsHits.Load(), f.routerHits.Load()
	if err = uiClose(s); err != nil {
		return err
	}
	s, err = c.Start(env)
	if err != nil {
		return err
	}
	if _, err = businessMetricCost(s, cost.Label); err != nil {
		return err
	}
	afterHash, err := businessSnapshotHashes(c.Data)
	if err != nil {
		return err
	}
	if err = businessCheck(c, "offline_restart_uses_snapshots",
		hash == afterHash && f.modelsHits.Load() == modelHits && f.routerHits.Load() == routerHits && f.unexpectedHits.Load() == 0,
		fmt.Sprintf("离线重启两份定价快照逐字节保留，实窗汇总金额为 %s，未发出在线请求", cost.Label)); err != nil {
		return err
	}
	c.Record("offline_snapshot_hashes", afterHash)
	if err = businessGoSettings(s, "Proxy"); err != nil {
		return err
	}
	if _, err = uiWaitNode(s, "reopened manual proxy", func(n Node) bool { return n.Label == "Proxy address" && n.Value == fixtureProxy }); err != nil {
		return err
	}
	if err = businessGoSettings(s, "Pricing"); err != nil {
		return err
	}
	if err = businessPress(s, "Open pricing.toml"); err != nil {
		return err
	}
	if err = uiEventually(c.Ctx, 8*time.Second, "isolated pricing template and managed opener", func() (bool, error) {
		trace, e := businessTrace(c)
		if e != nil {
			return false, e
		}
		raw, e := os.ReadFile(local)
		return e == nil && len(raw) > 10 && businessTraceCount(trace, "opener") == 1 &&
			slices.ContainsFunc(trace, func(entry businessTraceEntry) bool {
				return entry.Event == "opener" && strings.EqualFold(entry.Path, local)
			}), nil
	}); err != nil {
		return err
	}
	c.check("open_pricing_file_creates_template_in_root", true, "打开按钮创建隔离根 pricing.toml 模版，内建验收 opener 仅记录受控路径")
	return uiClose(s)
}

func businessInspectPricingRules(s *Session) error {
	for _, probe := range []struct {
		prefix string
		need   []string
	}{
		{"external/claude-opus-5-5", []string{"Synthetic peak/off-peak", "Asia/Shanghai", "09:00–18:00", "00:00–09:00", "Input · $12", "Output · $35", "Input · $2", "Output · $10"}},
		{"external/gpt-5.6", []string{"Through 272K", "Over 272K", "0 to below 272001 tokens", "272001 tokens and above", "Input · $4", "Input · $8", "Cache hit · $0.4", "Cache hit · $0.8"}},
		{"external/schedule-only-probe", []string{"B2 peak", "B2 off-peak", "Asia/Shanghai", "09:00–18:00", "00:00–09:00"}},
	} {
		description := "Pricing rules for " + probe.prefix
		item, err := businessSeek(s, description, "Model pricing", func(nodes []Node, w Window) (Node, bool) {
			for _, n := range nodes {
				if n.Description == description && n.Role == "button" && businessInWindow(n, w) {
					return n, true
				}
			}
			return Node{}, false
		})
		if err != nil {
			return err
		}
		if err = businessClick(s, item); err != nil {
			return err
		}
		labels, err := businessWaitPopover(s, description, probe.need)
		s.Case.Record(probe.prefix+"_rules", labels)
		if err != nil {
			return err
		}
		if err = s.Key("Escape"); err != nil {
			return err
		}
		if err = s.WaitGone(description); err != nil {
			return err
		}
	}
	s.Case.check("settings_segment_tags_expand_all_tiers_and_schedule", true, "三个模型实际价格表的分段/时段标签可以打开，核对边界、费率、时区、时段")
	return nil
}

func businessCacheTiers(c *Case) (err error) {
	defer businessFailureEvidence(c, &err)
	if err := uiSeed(c, nil); err != nil {
		return err
	}
	if err := writeCacheTiersFixture(c.Root, c.Data); err != nil {
		return err
	}
	s, err := c.Start()
	if err != nil {
		return err
	}
	if err = uiWaitRequests(s, 2, 15*time.Second); err != nil {
		return err
	}
	for _, probe := range []businessPriceProbe{
		{"known-tiers", "external/tiers-probe", "2026-10-06T01:00", []string{"Cache write (5m) · 1000000 × $3.75 / M = $3.75",
			"Cache write (1h) · 1000000 × $6 / M = $6", "$9.7695"},
			[]string{"Cache write ·", "Cache write tier unknown", "Estimated using"}},
		{"unknown-tiers", "external/tiers-probe", "2026-10-06T01:01", []string{"Cache write tier unknown",
			"Estimated using the overall cache write rate.", "Cache write · 2000000 × $3.75 / M = $7.5", "$7.5195"},
			[]string{"Cache write (5m)", "Cache write (1h)"}},
	} {
		labels, err := businessExactCost(s, probe)
		c.Record(probe.Name, labels)
		if err != nil {
			return err
		}
		if err = s.Capture("n18-" + probe.Name); err != nil {
			return err
		}
		if _, err = businessWaitPopover(s, "Row cost", probe.Contains); err != nil {
			return err
		}
		if err = businessCostClose(s); err != nil {
			return err
		}
	}
	facts, err := readIdentityFacts(c.Ctx, businessHistory(c))
	if err != nil {
		return err
	}
	if err = businessCheck(c, "n18_cache_totals_and_estimation",
		len(facts) == 2 && facts[0].Tokens[2] == "2000000" && facts[1].Tokens[2] == "2000000",
		"两条 SQLite 请求各 2000000 缓存写 token，截图前后分档与估算两种原生浮层均真实展开"); err != nil {
		return err
	}
	return uiClose(s)
}

func businessPricingStatus(c *Case) (err error) {
	defer businessFailureEvidence(c, &err)
	if err := uiSeed(c, nil); err != nil {
		return err
	}
	if err := writePricingFixture(c.Root); err != nil {
		return err
	}
	router := filepath.Join(c.Data, "pricing-openrouter.json")
	if _, err := openrouter.SyncWithBody(router, []byte(businessRouterBody), "2026-12-05T01:00:00Z"); err != nil {
		return err
	}
	marker := filepath.Join(c.Root, "pricing-status-fail")
	if err := writeBusinessFixtureFile(marker, nil); err != nil {
		return err
	}
	s, err := c.Start(map[string]string{"TOKENSCOPE_ACCEPTANCE_TEST_CASE": "pricing-status-error"})
	if err != nil {
		return err
	}
	const reject = "Pricing status unavailable · Synthetic pricing status failure"
	if _, err = businessWaitNotice(s, reject); err != nil {
		return err
	}
	if err = businessMoveFixture(c.Ctx, marker, filepath.Join(c.Root, "held-pricing-status-fail")); err != nil {
		return err
	}
	if err = businessPress(s, "Retry"); err != nil {
		return err
	}
	const supplement = "models.dev is not ready. Existing prices are still used."
	if _, err = businessWaitNotice(s, supplement); err != nil {
		return err
	}
	if err = s.WaitGone(reject); err != nil {
		return err
	}
	if _, err = businessMetricCost(s, "$"); err != nil {
		return err
	}
	trace, err := businessTrace(c)
	if err != nil {
		return err
	}
	if err = businessCheck(c, "price_status_read_error_retries_without_data_loss", businessTraceCount(trace, "pricing_status_rejected") == 1,
		"真实错误横幅在移除隔离故障后通过 Retry 恢复到仅补充源，汇总价格仍可用"); err != nil {
		return err
	}
	c.Prove("pricing_banner_distinguishes_dto_states", "同场景不同隔离轮分别观测无价格、部分同步失败、读取失败与仅有补充源四种提示，真实重试恢复")
	return uiClose(s)
}

func businessLargePricing(c *Case) (err error) {
	defer businessFailureEvidence(c, &err)
	if err := uiSeed(c, nil); err != nil {
		return err
	}
	const target = "large-fixture-model-0270"
	pricingFile := filepath.Join(c.Data, "pricing.toml")
	if err := writeBusinessFixtureFile(pricingFile, businessLargeTableSource(1)); err != nil {
		return err
	}
	hold := filepath.Join(c.Root, "pricing-view-hold")
	if err := writeBusinessFixtureFile(hold, nil); err != nil {
		return err
	}
	s, err := c.Start(map[string]string{"TOKENSCOPE_ACCEPTANCE_TEST_CASE": "pricing-view-gate"})
	if err != nil {
		return err
	}
	if err = businessGoSettings(s, "Pricing"); err != nil {
		return err
	}
	if err = uiEventually(c.Ctx, 8*time.Second, "startup pricing view entered its real asynchronous gate", func() (bool, error) {
		tr, e := businessTrace(c)
		return businessTraceCount(tr, "pricing_view_waiting") > 0, e
	}); err != nil {
		return err
	}
	if err = s.Press("About"); err != nil {
		return err
	}
	if _, err = s.Wait("Running version"); err != nil {
		return err
	}
	if _, err = os.Stat(hold); err != nil {
		return fmt.Errorf("pricing view completed before navigation check: %w", err)
	}
	c.Prove("large_pricing_does_not_block_settings_navigation", "加载 480 行价格表的真实后台回调已开始且仍被明确挂起，原生界面仍能切到关于并显示运行版本")
	if err = mark(c, "pricing-view-hold-released"); err != nil {
		return err
	}
	if err = s.Press("Pricing"); err != nil {
		return err
	}
	anchor, err := businessFindRow(s, "Model pricing", target, func(r businessTableRow) bool {
		return slices.Contains(r.Text, target)
	})
	if err != nil {
		return err
	}
	beforeY, err := businessStablePriceAnchor(s, target)
	if err != nil {
		return err
	}
	c.Record("large_price_table_initial", map[string]any{"target": target, "relative_y": beforeY, "row_id": anchor.Node.ID})
	if err = s.Capture("large-table-before-refresh"); err != nil {
		return err
	}
	if err = businessRefreshLargePrices(s, hold, "same", target, beforeY, "$1"); err != nil {
		return err
	}
	if err = os.WriteFile(pricingFile, businessLargeTableSource(2), 0600); err != nil {
		return err
	}
	if err = businessRefreshLargePrices(s, hold, "updated", target, beforeY, "$2"); err != nil {
		return err
	}
	// Press queues a native action. Verify the table actually unmounted
	// before returning, so the second press cannot target the previous frame.
	for _, section := range []string{"About", "Pricing"} {
		if err = s.Press(section); err != nil {
			return err
		}
		if err = businessWaitRoute(s, section); err != nil {
			return err
		}
	}
	if err = businessWaitPriceAnchor(s, target, beforeY, "$2"); err != nil {
		return err
	}
	if err = s.Capture("large-table-retained-anchor"); err != nil {
		return err
	}
	c.Prove("pricing_scroll_refresh_preserves_position", "真实 480 行表格滚到第二批 270 行，价格未变刷新、单价变更刷新及切页回来均保留同一行与纵向锚点")
	c.Record("large_price_table_anchor", map[string]any{"target": target, "relative_y": beforeY, "row_total": 480})
	return uiClose(s)
}

func businessRefreshLargePrices(s *Session, hold, phase, key string, y float64, rate string) error {
	c := s.Case
	before, err := businessTrace(c)
	if err != nil {
		return err
	}
	// Re-arm only after the previous price read completed. Keep the hold
	// marker stable while the app is checking it.
	if err := businessMoveFixture(c.Ctx, hold+"-released", filepath.Join(c.Root, "released-pricing-"+phase)); err != nil {
		return err
	}
	if err := businessPress(s, "Refresh"); err != nil {
		return err
	}
	if err := uiEventually(c.Ctx, 8*time.Second, "price table began "+phase+" refresh", func() (bool, error) {
		after, err := businessTrace(c)
		return businessTraceCount(after, "pricing_view_waiting") > businessTraceCount(before, "pricing_view_waiting"), err
	}); err != nil {
		return err
	}
	if err := mark(c, "pricing-view-hold-released"); err != nil {
		return err
	}
	if _, err := uiWaitNode(s, "enabled price refresh after "+phase, func(n Node) bool {
		return n.Label == "Refresh" && n.Role == "button" && !slices.Contains(n.States, "disabled")
	}); err != nil {
		return err
	}
	return businessWaitPriceAnchor(s, key, y, rate)
}

func businessLargeTableSource(unit int) []byte {
	var body strings.Builder
	for n := range 480 {
		fmt.Fprintf(&body, "[[model]]\nprefix = \"large-fixture-model-%04d\"\ninput = %s.0\noutput = 3.0\n", n, strconv.Itoa(unit))
	}
	return []byte(body.String())
}

func businessWaitPriceAnchor(s *Session, key string, y float64, rate string) error {
	last := math.Inf(1)
	return uiEventually(s.Case.Ctx, 8*time.Second, "large price table refresh kept visible "+key+" at its anchor", func() (bool, error) {
		nodes, err := s.Tree()
		if err != nil {
			return false, err
		}
		table, rows := businessTable(nodes, "Model pricing")
		for _, r := range rows {
			if uiVisible(r.Node) && slices.Contains(r.Text, key) && slices.Contains(r.Text, rate) {
				last = r.Node.Bounds.Y - table.Bounds.Y
				s.Case.Record("large_last_observed_anchor", map[string]any{"target": key, "relative_y": last, "baseline_relative_y": y, "rate": rate})
				return math.Abs(last-y) <= 2, nil
			}
		}
		return false, nil
	})
}

func businessStablePriceAnchor(s *Session, key string) (float64, error) {
	var y float64
	repeated := 0
	err := uiEventually(s.Case.Ctx, 8*time.Second, "stable table-relative anchor after native scroll", func() (bool, error) {
		nodes, err := s.Tree()
		if err != nil {
			return false, err
		}
		table, rows := businessTable(nodes, "Model pricing")
		for _, r := range rows {
			if !uiVisible(r.Node) || !slices.Contains(r.Text, key) {
				continue
			}
			current := r.Node.Bounds.Y - table.Bounds.Y
			if math.Abs(current-y) <= .125 {
				repeated++
			} else {
				repeated = 1
			}
			y = current
			return repeated >= 4, nil
		}
		repeated = 0
		return false, nil
	})
	return y, err
}
