package e2e

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const (
	ccsImportButton   = "Import usage from CCS"
	ccsConfirmButton  = "Confirm import"
	ccsPreviewHeading = "Import preview"
)

func businessCCS(c *Case) error {
	if err := businessCCSWorkflow(c); err != nil {
		return err
	}
	if err := c.Subcase("history-merge", businessCCSMerge); err != nil {
		return err
	}
	if err := c.Subcase("proxy-correction", businessCCSCorrection); err != nil {
		return err
	}
	return c.Subcase("covered-requests", businessCCSCoverage)
}

func businessCCSWorkflow(c *Case) (err error) {
	defer businessFailureEvidence(c, &err)
	if err := uiSeed(c, nil); err != nil {
		return err
	}
	if _, err := writeIdentityFixture(c.Root, false); err != nil {
		return err
	}
	source, err := writeCCSFixture(c.Root)
	if err != nil {
		return err
	}
	fingerprint, err := businessFileHash(source)
	if err != nil {
		return err
	}
	defer func() {
		hash, e := businessFileHash(source)
		if e == nil {
			e = businessCheck(c, "ccs_fixture_unchanged", hash == fingerprint, fmt.Sprintf("SHA-256 %s → %s", fingerprint, hash))
		}
		err = errors.Join(err, e)
	}()
	s, err := c.Start()
	if err != nil {
		return err
	}
	if err = uiWaitRequests(s, 16, 15*time.Second); err != nil {
		return err
	}
	if err = businessGroupBy(s, "By app", "Usage by app"); err != nil {
		return err
	}
	prior, err := businessTrace(c)
	if err != nil {
		return err
	}
	historyPath := businessHistory(c)
	baseline, err := inspectCCSHistory(c.Ctx, historyPath)
	if err != nil {
		return err
	}
	if err = businessGoSettings(s, "Usage data"); err != nil {
		return err
	}
	if _, err = businessReveal(s, source, nil); err != nil {
		return err
	}
	trace, err := businessTrace(c)
	if err != nil {
		return err
	}
	if err = businessCheck(c, "no_ccs_access_before_click",
		businessTraceCount(prior, "ccs_open") == 0 && businessTraceCount(trace, "ccs_open") == 0,
		"用量设置显示隔离来源路径但加载汇总、设置、读取路径均不打开来源库"); err != nil {
		return err
	}
	if err = businessCCSChooseZone(s, "Asia/Shanghai"); err != nil {
		return err
	}
	if err = businessCCSPreview(s); err != nil {
		return err
	}
	for _, text := range []string{"Importable 2 · Other apps 0 · Duplicates 0 · Invalid 0",
		"New 1 · Updated 0 · Existing 0 · Conflicts 1", "New daily totals 1 · Existing 0 · Conflicts 0 · Invalid 0",
		"Estimated net new tokens: 830"} {
		if _, err = s.Wait(text); err != nil {
			return err
		}
	}
	trace, err = businessTrace(c)
	if err != nil {
		return err
	}
	if err = businessCheck(c, "preview_counts_match_fixture", slices.ContainsFunc(trace, func(e businessTraceEntry) bool {
		return e.Event == "ccs_open" && strings.EqualFold(e.Path, source)
	}), "预览的两个来源请求含一个已存、一个新增，token 净新增 830，另有一条日总计；后台只读打开隔离来源"); err != nil {
		return err
	}
	if err = businessPress(s, "Cancel"); err != nil {
		return err
	}
	if err = s.WaitGone(ccsPreviewHeading); err != nil {
		return err
	}
	after, err := inspectCCSHistory(c.Ctx, historyPath)
	if err != nil {
		return err
	}
	if err = businessCheck(c, "cancel_discards_without_writing", baseline == after,
		fmt.Sprintf("实际预览关闭后，SQLite 事实与审计批次不变：%+v", after)); err != nil {
		return err
	}

	if err = businessCCSPreview(s); err != nil {
		return err
	}
	if err = businessCCSCommit(s, "Import complete: 1 new · 0 updated · 1 daily totals"); err != nil {
		return err
	}
	imported, err := inspectCCSHistory(c.Ctx, historyPath)
	if err != nil {
		return err
	}
	if err = businessCheck(c, "confirm_imports_one_batch_as_union",
		imported.Requests == baseline.Requests+1 && imported.Batches == baseline.Batches+1 &&
			imported.Rollups == 1 && imported.RollupRequests == 3 && imported.RollupTokens == [4]int{900, 60, 10, 20} &&
			businessBucketDelta(imported.RequestTokens, baseline.RequestTokens) == [4]int{700, 90, 10, 30} &&
			imported.NativeOverlap == 1 && imported.CCSOnly == 1,
		fmt.Sprintf("导入只追加一个请求与一个 3 请求日总计，原生日志不双计：%+v", imported)); err != nil {
		return err
	}
	if err = businessGoSummary(s); err != nil {
		return err
	}
	if err = uiWaitRequests(s, 20, 10*time.Second); err != nil {
		return err
	}
	if err = businessObserveCCSDaily(s, "2026-10-05"); err != nil {
		return err
	}
	if err = s.Capture("ccs-union"); err != nil {
		return err
	}
	if err = businessHoverSettings(s, "claude-opus-5-5", "Reasoning effort  medium", "ccs-settings"); err != nil {
		return err
	}
	if err = businessGoSettings(s, "Usage data"); err != nil {
		return err
	}
	if err = businessCCSPreview(s); err != nil {
		return err
	}
	if err = businessCCSCommit(s, "Import complete: 0 new · 0 updated · 0 daily totals"); err != nil {
		return err
	}
	repeated, err := inspectCCSHistory(c.Ctx, historyPath)
	if err != nil {
		return err
	}
	expect := imported
	expect.Batches++
	if err = businessCheck(c, "repeat_import_adds_nothing", repeated == expect,
		fmt.Sprintf("重导入仅增加审计批次，所有使用值不变：%+v", repeated)); err != nil {
		return err
	}
	if err = businessCCSChooseZone(s, "UTC"); err != nil {
		return err
	}
	if err = businessCCSPreview(s); err != nil {
		return err
	}
	if err = businessCCSCommit(s, "Import complete: 0 new · 0 updated · 0 daily totals"); err != nil {
		return err
	}
	zoned, err := inspectCCSHistory(c.Ctx, historyPath)
	if err != nil {
		return err
	}
	expect.Batches++
	expect.Timezone = "UTC"
	if err = businessCheck(c, "source_timezone_change_is_idempotent", zoned == expect,
		fmt.Sprintf("切换源统计时区后仍只有原日总计，元数据改为 UTC：%+v", zoned)); err != nil {
		return err
	}
	c.Record("history_transition", []ccsHistory{baseline, imported, repeated, zoned})

	held := filepath.Join(c.Root, "held-cc-switch.db")
	if err = businessMoveFixture(c.Ctx, source, held); err != nil {
		return err
	}
	err = func() error {
		if err := businessPress(s, ccsImportButton); err != nil {
			return err
		}
		alert, err := uiWaitNode(s, "CCS preview failure", func(n Node) bool {
			return n.Role == "alert" && n.Label != ""
		})
		if err != nil {
			return err
		}
		if err = s.WaitGone(ccsPreviewHeading); err != nil {
			return err
		}
		c.Record("ccs_missing_source_error", alert.Label)
		return nil
	}()
	// Restore the original synthetic source for the recovery probe.
	err = errors.Join(err, businessMoveFixture(c.Ctx, held, source))
	if err != nil {
		return err
	}
	if err = businessCCSPreview(s); err != nil {
		return err
	}
	if err = businessPress(s, "Cancel"); err != nil {
		return err
	}
	if err = s.WaitGone(ccsPreviewHeading); err != nil {
		return err
	}
	failed, err := inspectCCSHistory(c.Ctx, historyPath)
	if err != nil {
		return err
	}
	if err = businessCheck(c, "failure_recovers_by_new_preview", zoned == failed,
		"隔离输入缺失时实窗报错且无预览；原样恢复后可重新预览与取消，未改历史"); err != nil {
		return err
	}
	if err = businessGoSettings(s, "General"); err != nil {
		return err
	}
	if err = businessSelect(s, "Reporting time zone", "Asia/Shanghai", true); err != nil {
		return err
	}
	if err = uiEventually(c.Ctx, 5*time.Second, "new report time zone on disk", func() (bool, error) {
		p, e := loadBusinessSettings(c.Ctx, uiSettingsPath(c))
		return p.Timezone != nil && *p.Timezone == "Asia/Shanghai", e
	}); err != nil {
		return err
	}
	if err = businessGoSummary(s); err != nil {
		return err
	}
	if err = businessGroupBy(s, "By day", "Usage trend"); err != nil {
		return err
	}
	if _, err = businessWaitNotice(s, "Daily totals use a different source time zone."); err != nil {
		return err
	}
	if err = businessCCSNoticeAction(s, "Show only requests"); err != nil {
		return err
	}
	if err = businessGroupBy(s, "By app", "Usage by app"); err != nil {
		return err
	}
	if err = uiWaitRequests(s, 17, 10*time.Second); err != nil {
		return err
	}
	if err = businessCCSRevealNotice(s, "Daily totals are excluded from this view."); err != nil {
		return err
	}
	if err = businessCCSNoticeAction(s, "Include daily totals automatically"); err != nil {
		return err
	}
	if err = uiWaitRequests(s, 20, 10*time.Second); err != nil {
		return err
	}
	if err = businessObserveCCSDaily(s, "2026-10-05"); err != nil {
		return err
	}
	c.check("detail_only_hides_rollups_and_discloses_granularity", true, "同为按应用，真实汇总依次显示 20 → 17 → 20 条；只记录请求时有明确排除日总计提示")
	if err = s.Capture("ccs-restored"); err != nil {
		return err
	}
	return uiClose(s)
}

func businessBucketDelta(after, before [4]int) (delta [4]int) {
	for i := range delta {
		delta[i] = after[i] - before[i]
	}
	return delta
}

func businessCCSChooseZone(s *Session, zone string) error {
	return businessSelect(s, "Source time zone", zone, false)
}

func businessCCSPreview(s *Session) error {
	if err := businessPress(s, ccsImportButton); err != nil {
		return err
	}
	_, err := businessReveal(s, ccsPreviewHeading, nil)
	return err
}

func businessCCSCommit(s *Session, label string) error {
	if err := businessPress(s, ccsConfirmButton); err != nil {
		return err
	}
	_, err := s.Wait(label)
	return err
}

func businessCCSNoticeAction(s *Session, label string) error {
	if err := businessCCSRevealNotice(s, label); err != nil {
		return err
	}
	return businessPress(s, label)
}

func businessCCSRevealNotice(s *Session, label string) error {
	nodes, err := s.Tree()
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(nodes, func(n Node) bool { return n.Label == label }) {
		if err := businessPress(s, "Expand notices"); err != nil {
			return err
		}
	}
	_, err = s.Wait(label)
	return err
}

func businessObserveCCSDaily(s *Session, day string) error {
	row, err := businessFindRow(s, "Request details", "CCS daily total", func(r businessTableRow) bool {
		return slices.Contains(r.Text, day+"\nCCS daily total") && slices.Contains(r.Text, "Claude Code · CCS")
	})
	if err != nil {
		return err
	}
	button, err := businessButtonIn(s, row.Node, func(n Node) bool { return n.Role == "button" && strings.HasPrefix(n.Label, "$") })
	if err != nil {
		return err
	}
	if err = s.Client.Act(s.Case.Ctx, s.Window, button.ID, "press", nil); err != nil {
		return err
	}
	labels, err := businessWaitPopover(s, "Row cost", []string{
		"Daily cost (fully recorded)", "$1.5000",
		"Only daily totals are available for this history",
	})
	s.Case.Record("ccs_daily_cost", labels)
	if err != nil {
		return err
	}
	for _, raw := range []string{"full", "partial", "absent", "rollup_only", "mixed"} {
		if slices.Contains(labels, raw) {
			return fmt.Errorf("CCS daily cost exposes internal state %q", raw)
		}
	}
	return businessCostClose(s)
}

func businessCCSMerge(c *Case) (err error) {
	defer businessFailureEvidence(c, &err)
	if err := uiSeed(c, nil); err != nil {
		return err
	}
	source, err := writeCCSMergeFixture(c.Root)
	if err != nil {
		return err
	}
	s, err := c.Start()
	if err != nil {
		return err
	}
	if err = uiWaitRequests(s, 1, 15*time.Second); err != nil {
		return err
	}
	if err = businessGoSettings(s, "Usage data"); err != nil {
		return err
	}
	if err = businessCCSPreview(s); err != nil {
		return err
	}
	if err = businessCCSCommit(s, "Import complete: 1 new · 0 updated · 0 daily totals"); err != nil {
		return err
	}
	before, err := inspectCCSHistory(c.Ctx, businessHistory(c))
	if err != nil {
		return err
	}
	if err = businessCheck(c, "proxy_and_native_separate", before.Requests == 2 && before.RequestTokens == [4]int{220, 60}, fmt.Sprintf("%+v", before)); err != nil {
		return err
	}
	if err = addCCSMergeDonor(c.Ctx, source); err != nil {
		return err
	}
	fingerprint, err := businessFileHash(source)
	if err != nil {
		return err
	}
	for i, step := range []struct{ count, tokens int }{{1, 130}, {0, 0}} {
		if err = businessCCSPreview(s); err != nil {
			return err
		}
		preview := fmt.Sprintf("Duplicate records to merge %d · Tokens to remove %d", step.count, step.tokens)
		if _, err = businessReveal(s, preview, nil); err != nil {
			return err
		}
		if _, err = s.Wait("Estimated net new tokens: 0"); err != nil {
			return err
		}
		if i == 0 {
			if err = s.Capture("ccs-merge-preview"); err != nil {
				return err
			}
		}
		unchanged, err := inspectCCSHistory(c.Ctx, businessHistory(c))
		if err != nil {
			return err
		}
		if unchanged != before {
			return errors.New("CCS merge preview changed history")
		}
		if err = businessCCSCommit(s, "Import complete: 0 new · 0 updated · 0 daily totals"); err != nil {
			return err
		}
		receipt := fmt.Sprintf("Duplicate records merged %d · Tokens removed %d", step.count, step.tokens)
		if _, err = businessReveal(s, receipt, nil); err != nil {
			return err
		}
		if i == 0 {
			if err = s.Capture("ccs-merge-receipt"); err != nil {
				return err
			}
		}
		after, err := inspectCCSHistory(c.Ctx, businessHistory(c))
		if err != nil {
			return err
		}
		if err = businessCheck(c, fmt.Sprintf("merge_receipt_%d", i), after.Batches == before.Batches+1 && after.Requests == 1 && after.RequestTokens == [4]int{120, 30}, fmt.Sprintf("%s · %s · %+v", preview, receipt, after)); err != nil {
			return err
		}
		before = after
	}
	hash, err := businessFileHash(source)
	if err != nil {
		return err
	}
	if err = businessCheck(c, "merge_fixture_unchanged", hash == fingerprint, hash); err != nil {
		return err
	}
	return uiClose(s)
}

func businessCCSCorrection(c *Case) (err error) {
	defer businessFailureEvidence(c, &err)
	if err := uiSeed(c, nil); err != nil {
		return err
	}
	source, err := writeCCSCorrectionFixture(c.Ctx, c.Root, businessHistory(c))
	if err != nil {
		return err
	}
	hash, err := businessFileHash(source)
	if err != nil {
		return err
	}
	s, err := c.Start()
	if err != nil {
		return err
	}
	if err = uiWaitRequests(s, 3, 15*time.Second); err != nil {
		return err
	}
	if err = businessGoSettings(s, "Usage data"); err != nil {
		return err
	}
	if err = businessCCSPreview(s); err != nil {
		return err
	}
	const breakdown = "Non-cached input 0 · Output 0 · Cache write −50 · Cache read 0"
	for _, label := range []string{"New 0 · Updated 2 · Existing 1 · Conflicts 0", "Estimated net new tokens: 0",
		"Duplicate records to merge 0 · Tokens to remove 0", "Proxy corrections planned 2 · Token change −50", breakdown} {
		if _, err = businessReveal(s, label, nil); err != nil {
			return err
		}
	}
	if err = s.Capture("ccs-correction-preview"); err != nil {
		return err
	}
	before, err := inspectCCSHistory(c.Ctx, businessHistory(c))
	if err != nil {
		return err
	}
	if err = businessCheck(c, "correction_preview_read_only", before.Batches == 2 && before.Requests == 3 && before.RequestTokens == [4]int{330, 90, 50, 0}, fmt.Sprintf("%+v", before)); err != nil {
		return err
	}
	if err = businessCCSCommit(s, "Import complete: 0 new · 2 updated · 0 daily totals"); err != nil {
		return err
	}
	for _, label := range []string{"Proxy corrections applied 2 · Token change −50", breakdown} {
		if _, err = businessReveal(s, label, nil); err != nil {
			return err
		}
	}
	if err = s.Capture("ccs-correction-receipt"); err != nil {
		return err
	}
	after, err := inspectCCSHistory(c.Ctx, businessHistory(c))
	if err != nil {
		return err
	}
	if err = businessCheck(c, "correction_receipt_matches_history", after.Batches == 3 && after.Requests == 3 && after.RequestTokens == [4]int{330, 90, 0, 0}, fmt.Sprintf("%+v", after)); err != nil {
		return err
	}
	final, err := businessFileHash(source)
	if err != nil {
		return err
	}
	if err = businessCheck(c, "correction_source_unchanged", final == hash, final); err != nil {
		return err
	}
	return uiClose(s)
}

func businessCCSCoverage(c *Case) (err error) {
	defer businessFailureEvidence(c, &err)
	if err := uiSeed(c, nil); err != nil {
		return err
	}
	if _, err := writeIdentityFixture(c.Root, false); err != nil {
		return err
	}
	source, err := writeCCSCoverageFixture(c.Ctx, c.Root)
	if err != nil {
		return err
	}
	fingerprint, err := businessFileHash(source)
	if err != nil {
		return err
	}
	s, err := c.Start()
	if err != nil {
		return err
	}
	if err = uiWaitRequests(s, 236, 15*time.Second); err != nil {
		return err
	}
	if err = businessGoSettings(s, "Usage data"); err != nil {
		return err
	}
	if err = businessCCSChooseZone(s, "UTC"); err != nil {
		return err
	}
	if err = businessCCSPreview(s); err != nil {
		return err
	}
	if err = businessCCSCommit(s, "Import complete: 1 new · 0 updated · 1 daily totals"); err != nil {
		return err
	}
	if err = businessGoSummary(s); err != nil {
		return err
	}
	if err = uiWaitRequests(s, 239, 10*time.Second); err != nil {
		return err
	}
	day, err := businessGroup(s, "2026-10-06", 225)
	if err != nil {
		return err
	}
	if err = businessActivateRow(s, day.Node); err != nil {
		return err
	}
	if err = businessWaitDrill(c, "day", "2026-10-06"); err != nil {
		return err
	}
	if err = businessObserveCCSDaily(s, "2026-10-06"); err != nil {
		return err
	}
	tail, err := businessFindRow(s, "Request details", "covered native Opus request past row 200", func(r businessTableRow) bool {
		return slices.Contains(r.Text, "claude-opus-5-5") &&
			slices.Contains(r.Text, "2026-10-06 01:00:00\nCovered by a CCS daily total")
	})
	if err != nil {
		return err
	}
	c.Record("covered_native_tail", tail.Text)
	if err = s.Capture("ccs-mixed-coverage"); err != nil {
		return err
	}
	hash, err := businessFileHash(source)
	if err != nil {
		return err
	}
	if err = businessCheck(c, "covered_fixture_unchanged", hash == fingerprint, hash); err != nil {
		return err
	}
	c.Prove("rollup_drilldown_rows", "真实按日下钻有独立 Claude Code · CCS 应用列及日粒度汇总，浮层显示来源费用 $1.5000。滚动进入混合明细第 2 页后，原生同模型请求仍在并有被覆盖标记")
	return uiClose(s)
}
