//go:build windows

package integration_test

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/ccsimport"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/query"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/core/settings"
	"github.com/ywltby/tokenscope/internal/core/source/discovery"
	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
	"github.com/ywltby/tokenscope/internal/testutil"
	"golang.org/x/sys/windows"
)

func codeBuddyFixture(t *testing.T) (string, string, report.SummaryOptions) {
	t.Helper()
	root := testutil.RecycledTempDir(t)
	projects := filepath.Join(root, "codebuddy-cli", "projects")
	file := filepath.Join(projects, "demo", "s1.jsonl")
	fixture, err := os.ReadFile(filepath.Join(portCheckoutRoot(t), "testdata", "fixtures", "codebuddy", "projects", "demo", "s1.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	midnight := time.Date(2026, 7, 17, 16, 0, 0, 0, time.UTC)
	body := strings.NewReplacer(
		"1791900000000", strconv.FormatInt(midnight.Add(-time.Second).UnixMilli(), 10),
		"1791900001000", strconv.FormatInt(midnight.UnixMilli(), 10),
	).Replace(string(fixture))
	portWrite(t, file, body)
	data := filepath.Join(root, "owned")
	portWrite(t, filepath.Join(data, "pricing-modelsdev.json"), `{"v":2,"synced_at":"t","entries":[{"id":"hy4-preview","input":1,"output":2}]}`)
	agent, timezone := model.CodeBuddyCLI, "Asia/Shanghai"
	opts := portReportOptions(data, []report.SourcePlan{{Agent: agent, Root: projects}})
	opts.Agent, opts.Timezone, opts.By = &agent, &timezone, aggregate.ByDay
	return file, body, opts
}

func codeBuddySummary(t *testing.T, service *report.Service, opts report.SummaryOptions, collect bool) report.SummaryReport {
	t.Helper()
	h, err := service.QueryBegin(t.Context(), opts, collect)
	if err != nil {
		t.Fatal(err)
	}
	summary, err := service.QuerySummary(t.Context(), h.QueryID)
	if err != nil {
		t.Fatal(err)
	}
	return summary
}

func TestCodeBuddyPlaceholderStepSurvivesReplayAndUpgrade(t *testing.T) {
	for _, mode := range []string{"forward", "reverse", "incremental", "v3"} {
		t.Run(mode, func(t *testing.T) {
			file, _, opts := codeBuddyFixture(t)
			good := fmt.Sprintf(codeBuddyRepairLine, 7, 3)
			newer := strings.NewReplacer("sample-model", "-", "1791900000123", "1791900000124", "C:/work/known", "D:/new").Replace(good)
			other := strings.NewReplacer("sample-model", "hy4-preview", "same-step", "second").Replace(fmt.Sprintf(codeBuddyRepairLine, 7, 0))
			body := good + newer + other
			if mode == "reverse" {
				body = newer + good + other
			}
			if mode == "incremental" || mode == "v3" {
				seed := good
				if mode == "v3" {
					seed = other
				}
				portWrite(t, file, seed)
				s := portService(t)
				before := codeBuddySummary(t, s, opts, true)
				s.Release(before.QueryID)
				if err := s.Close(); err != nil {
					t.Fatal(err)
				}
			}
			portWrite(t, file, body)
			if mode == "v3" {
				// Successful v3 registration with the first step missing.
				stat, err := os.Stat(file)
				if err != nil {
					t.Fatal(err)
				}
				db, err := sqliteengine.OpenReadWrite(filepath.Join(opts.DataDir, "history.db"), time.Second)
				if err != nil {
					t.Fatal(err)
				}
				fingerprint := fmt.Sprintf("%d:%d", stat.Size(), stat.ModTime().UnixMilli())
				if ns := stat.ModTime().Nanosecond() % 1_000_000; ns != 0 {
					fingerprint += "." + strconv.Itoa(ns)
				}
				_, err = db.ExecContext(t.Context(), "UPDATE source_files SET context_revision='7|codebuddy-v3',fingerprint=?,size_bytes=?,mtime_ms=? WHERE app='codebuddy-cli'", fingerprint, stat.Size(), stat.ModTime().UnixMilli())
				if closeErr := db.Close(); err != nil || closeErr != nil {
					t.Fatalf("seed registration: %v / %v", err, closeErr)
				}
			}
			for round := range 3 {
				opts.Refresh = round == 2
				s := portService(t)
				summary := codeBuddySummary(t, s, opts, true)
				if summary.Totals.Requests != 2 || summary.Totals.Tokens.Total().String() != "17" {
					t.Fatalf("round %d got %d requests / %s tokens, want 2 / 17: %v", round, summary.Totals.Requests, summary.Totals.Tokens.Total().String(), summary.Warnings)
				}
				page, err := s.QueryEvents(t.Context(), summary.QueryID, query.EventFilter{})
				if err != nil || len(page.Rows) != 2 {
					t.Fatalf("detail %+v / %v", page, err)
				}
				row := page.Rows[0]
				if row.Model != model.UnknownModel || row.CostUSD != nil || row.Project != "D:/new" {
					t.Fatalf("mixed old model/project with new observation: %+v", row)
				}
				s.Release(summary.QueryID)
				if err := s.Close(); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func codeBuddyCheckTotals(t *testing.T, summary report.SummaryReport) {
	t.Helper()
	if summary.Totals.Requests != 2 || summary.Totals.Tokens.Total().String() != "1747" {
		t.Fatalf("expected two CodeBuddy requests totaling 1747 tokens, got %+v", summary)
	}
	portAssertBuckets(t, summary.Totals.Tokens, model.TokenCounts{Input: 300, Output: 47, CacheRead: 1400})
}

func TestCodeBuddyCLIReportPagesAndHistory(t *testing.T) {
	file, body, opts := codeBuddyFixture(t)
	opts.AcceptanceRoot = filepath.Dir(opts.DataDir)
	s := portService(t)
	ctx := t.Context()
	summary := codeBuddySummary(t, s, opts, true)
	codeBuddyCheckTotals(t, summary)
	days := make(map[string]aggregate.Group)
	for _, group := range summary.Groups {
		days[group.Key] = group
	}
	first, second := days["2026-07-17"], days["2026-07-18"]
	if first.Requests != 1 || second.Requests != 1 {
		t.Fatalf("Shanghai midnight split: %+v", days)
	}
	portAssertBuckets(t, first.Tokens, model.TokenCounts{Input: 200, Output: 40, CacheRead: 1000})
	portAssertBuckets(t, second.Tokens, model.TokenCounts{Input: 100, Output: 7, CacheRead: 400})
	if first.CostUSD.String() != "0.00028" || first.UnknownPricing || !second.UnknownPricing || second.TotalCostUSD != nil {
		t.Fatalf("priced and missing-price groups: %+v, %+v", first, second)
	}

	project, one := "C:/work/demo", 1
	filter := query.EventFilter{Project: &project, Limit: &one}
	for _, want := range []struct{ id, model string }{
		{`["step","m1",2]`, "glm-5.3"},
		{`["step","m1",1]`, "hy4-preview"},
	} {
		page, err := s.QueryEvents(ctx, summary.QueryID, filter)
		if err != nil || page.Total != 2 || len(page.Rows) != 1 {
			t.Fatalf("page for %s: %+v, %v", want.id, page, err)
		}
		row := page.Rows[0]
		if row.Agent != model.CodeBuddyCLI || row.RecordID != want.id || row.Model != want.model ||
			row.SessionID != "s1" || row.Project != project || row.SessionInitialCWD == nil || *row.SessionInitialCWD != project {
			t.Fatalf("paged request for %s: %+v", want.id, row)
		}
		if row.Model == "hy4-preview" && (row.CostUSD == nil || row.CostUSD.String() != first.CostUSD.String()) ||
			row.Model == "glm-5.3" && (row.CostUSD != nil || row.EventCWD == nil || *row.EventCWD != project+"/sub") {
			t.Fatalf("paged cost or event cwd for %s: %+v", want.id, row)
		}
		filter.Before = &row.Cursor
	}
	page, err := s.QueryEvents(ctx, summary.QueryID, filter)
	if err != nil || len(page.Rows) != 0 || page.Total != 2 {
		t.Fatalf("end of project pages: %+v, %v", page, err)
	}
	modelName, day := "glm-5.3", "2026-07-18"
	page, err = s.QueryEvents(ctx, summary.QueryID, query.EventFilter{Model: &modelName, Day: &day, Project: &project})
	if err != nil || page.Total != 1 || len(page.Rows) != 1 || page.Rows[0].RecordID != `["step","m1",2]` {
		t.Fatalf("model, project and local day drill: %+v, %v", page, err)
	}
	s.Release(summary.QueryID)

	duplicate := filepath.Join(filepath.Dir(file), "copy.jsonl")
	portWrite(t, duplicate, body)
	repeated := codeBuddySummary(t, s, opts, true)
	codeBuddyCheckTotals(t, repeated)
	s.Release(repeated.QueryID)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened := portService(t)
	afterRestart := codeBuddySummary(t, reopened, opts, true)
	codeBuddyCheckTotals(t, afterRestart)
	reopened.Release(afterRestart.QueryID)
	for _, path := range []string{file, duplicate} {
		if err := os.Rename(path, filepath.Join(opts.DataDir, filepath.Base(path))); err != nil {
			t.Fatal(err)
		}
	}
	afterRemoval := codeBuddySummary(t, reopened, opts, true)
	codeBuddyCheckTotals(t, afterRemoval)
	reopened.Release(afterRemoval.QueryID)

	portWrite(t, file, strings.ReplaceAll(body, `"sessionId":"s1"`, `"sessionId":"uncollected"`))
	opts.SourcePlans = []report.SourcePlan{}
	disabled := codeBuddySummary(t, reopened, opts, true)
	codeBuddyCheckTotals(t, disabled)
	if len(disabled.Sources) != 0 {
		t.Fatalf("disabled source scanned: %+v", disabled.Sources)
	}
}

func TestCodeBuddyCLIRetriesLockedFileOnNextQuery(t *testing.T) {
	file, body, opts := codeBuddyFixture(t)
	name, err := windows.UTF16PtrFromString(file)
	if err != nil {
		t.Fatal(err)
	}
	hold, err := windows.CreateFile(name, windows.GENERIC_READ|windows.GENERIC_WRITE, 0,
		nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if hold != 0 {
			_ = windows.CloseHandle(hold)
		}
	}()
	if _, err := os.ReadFile(file); !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
		t.Fatalf("expected an exclusive Windows lock: %v", err)
	}
	s := portService(t)
	blocked := codeBuddySummary(t, s, opts, false)
	if blocked.Totals.Requests != 0 || len(blocked.Sources) != 1 || blocked.Sources[0].Stats.IOErrors == 0 || len(blocked.Warnings) == 0 {
		t.Fatalf("locked file: %+v", blocked)
	}
	cache, err := s.CacheStats(t.Context(), opts)
	if err != nil || cache.Files != 0 {
		t.Fatalf("locked file was registered as parsed: %+v, %v", cache, err)
	}
	s.Release(blocked.QueryID)
	if err := windows.CloseHandle(hold); err != nil {
		t.Fatal(err)
	}
	hold = 0
	recovered := codeBuddySummary(t, s, opts, false)
	codeBuddyCheckTotals(t, recovered)
	cache, err = s.CacheStats(t.Context(), opts)
	if err != nil || cache.Files != 1 {
		t.Fatalf("recovered file fingerprint: %+v, %v", cache, err)
	}
	s.Release(recovered.QueryID)

	// A healthy ordinary query reuses the last collection. This distinguishes
	// recovery above from a configuration that accidentally forces every scan.
	portWrite(t, filepath.Join(filepath.Dir(file), "new.jsonl"), strings.ReplaceAll(body, `"sessionId":"s1"`, `"sessionId":"s2"`))
	reused := codeBuddySummary(t, s, opts, false)
	codeBuddyCheckTotals(t, reused)
	s.Release(reused.QueryID)
	collected := codeBuddySummary(t, s, opts, true)
	if collected.Totals.Requests != 4 {
		t.Fatalf("control file was not collectible: %+v", collected)
	}
}

func TestCodeBuddyCLIPartialFinalLineRecovers(t *testing.T) {
	file, body, opts := codeBuddyFixture(t)
	if !strings.HasSuffix(body, "\n") {
		t.Fatal("fixture must end with a newline")
	}
	cut := len(body) - 1
	portWrite(t, file, body[:cut])
	s := portService(t)
	prefix := codeBuddySummary(t, s, opts, false)
	if prefix.Totals.Requests != 1 || prefix.Totals.Tokens.Total().String() != "1240" {
		t.Fatalf("valid prefix before partial line: %+v", prefix)
	}
	cache, err := s.CacheStats(t.Context(), opts)
	if err != nil || cache.Files != 0 {
		t.Errorf("unterminated file registered as completely parsed: %+v, %v", cache, err)
	}
	s.Release(prefix.QueryID)
	log, err := os.OpenFile(file, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, writeErr := log.WriteString(body[cut:])
	if err := errors.Join(writeErr, log.Close()); err != nil {
		t.Fatal(err)
	}
	completed := codeBuddySummary(t, s, opts, false)
	codeBuddyCheckTotals(t, completed)
	cache, err = s.CacheStats(t.Context(), opts)
	if err != nil || cache.Files != 1 {
		t.Fatalf("completed file was not registered: %+v, %v", cache, err)
	}
	s.Release(completed.QueryID)

	const project = "D:/work/other"
	const rawModel = "custom-local:hy4-preview"
	portWrite(t, file, `{"type":"message","role":"assistant","sessionId":"s1","timestamp":1784304001000,"cwd":"`+project+`","providerData":{"messageId":"m1","stepSeq":3,"requestModelId":"`+rawModel+`","usage":{"inputTokens":500,"outputTokens":7,"inputTokensDetails":[{"cached_tokens":400}]}}}`+"\n")
	rewritten := codeBuddySummary(t, s, opts, true)
	if rewritten.Totals.Requests != 3 || rewritten.Totals.Tokens.Total().String() != "2254" || rewritten.Totals.CostUSD.String() != "0.000394" {
		t.Fatalf("truncated rewrite did not retain earlier events and add the priced step: %+v", rewritten)
	}
	otherProject := project
	page, err := s.QueryEvents(t.Context(), rewritten.QueryID, query.EventFilter{Project: &otherProject})
	if err != nil || page.Total != 1 || len(page.Rows) != 1 || page.Rows[0].Model != rawModel ||
		page.Rows[0].CostUSD == nil || page.Rows[0].CostUSD.String() != "0.000114" {
		t.Fatalf("project switch and wrapped model pricing: %+v, %v", page, err)
	}
}

func TestCodeBuddyCLINestedRootsKeepEachLayoutAndDeduplicateClaims(t *testing.T) {
	file, body, opts := codeBuddyFixture(t)
	projects := opts.SourcePlans[0].Root
	nested := filepath.Dir(file)
	session := filepath.Join(nested, "s1")
	// The direct child is a project for the outer root and also a configured
	// projects root. Only the second role can find this transcript.
	portWrite(t, filepath.Join(nested, "child", "main.jsonl"),
		strings.ReplaceAll(body, `"sessionId":"s1"`, `"sessionId":"nested"`))
	// This file is a subagent from the outer root and a main transcript from
	// the session root. Both layouts are valid, but it must be parsed once.
	portWrite(t, filepath.Join(session, "subagents", "member.jsonl"),
		strings.ReplaceAll(body, `"sessionId":"s1"`, `"sessionId":"worker"`))
	opts.AcceptanceRoot = filepath.Dir(opts.DataDir)
	opts.SourcePlans = nil
	opts.Discovery = &discovery.Context{
		AcceptanceRoot: opts.AcceptanceRoot,
		DefaultRoots:   map[model.AgentKind][]string{model.CodeBuddyCLI: {projects}},
	}
	opts.Settings.Sources.CodeBuddyCLI = &settings.SourceConfig{
		Enabled: true, AutoDiscover: true,
		AdditionalPaths: []settings.AdditionalSourcePath{{Path: session, Enabled: true}, {Path: nested, Enabled: true}},
	}
	summary := codeBuddySummary(t, portService(t), opts, false)
	if summary.Totals.Requests != 6 || len(summary.Sources) != 1 || summary.Sources[0].Stats.FilesScanned != 3 {
		t.Fatalf("first collect missed a valid root or scanned a duplicate: requests=%d sources=%+v",
			summary.Totals.Requests, summary.Sources)
	}
	portAssertBuckets(t, summary.Totals.Tokens, model.TokenCounts{Input: 900, Output: 141, CacheRead: 4200})
}

func TestCodeBuddyCLICCSPreviewSkipsRequestsAndRollups(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	src := portNewCCSFeeSource(t, root, nil)
	when := portRollupStamp(t, portFeeDay20+"T01:00:00Z")
	portInsertCCSCoverageRequest(t, src, "codebuddy-request", "codebuddy", "hy4-preview", when, 1000)
	portCCSFixtureUpdate(t, src, `INSERT INTO usage_daily_rollups VALUES(?,'codebuddy','p1','hy4-preview','',1,1000,0,0,0,0,NULL)`, portFeeDay20)
	h := portCCSCoverageHistory(t, root)
	imp := ccsimport.NewImporterWithClock(h, func() time.Time { return when })
	p := portCCSCoveragePreview(t, imp, root, src)
	if p.RequestsTotal != 1 || p.RequestsSkippedOtherApp != 1 || p.RequestsImportable != 0 || p.WouldInsert != 0 ||
		p.RollupsRejected != 1 || p.RollupsNew != 0 || len(p.UnsupportedApps) != 1 || p.UnsupportedApps[0].App != "codebuddy" {
		t.Fatalf("CCS CodeBuddy preview: %+v", p)
	}
}

func TestCodeBuddyCLIIdentitiesAcrossCollectionsAndRestart(t *testing.T) {
	type identity struct {
		session, message string
		step             int // -1 denotes a top-level record ID
	}
	const parent = "s"
	const child = "s|x"
	const message = "x|z:\"汉"
	const topID = "line|:\"标"
	fallback := identity{parent, topID, -1}
	step0, step1 := identity{parent, message, 0}, identity{parent, message, 1}
	step2, step3, step4 := identity{parent, message, 2}, identity{parent, message, 3}, identity{parent, message, 4}
	childSame := identity{child, message, 0}
	// A delimiter-joined identity would collide with (parent, message, 0).
	childCollision := identity{child, "z:\"汉", 0}

	row := func(k identity, tick, input, output int) string {
		fields := ""
		if k.step >= 0 {
			fields = fmt.Sprintf(`"messageId":%q,"stepSeq":%d,`, k.message, k.step)
		}
		return fmt.Sprintf(`{"type":"function_call","sessionId":%q,"id":%q,"timestamp":%d,"providerData":{%s"model":"hy4-preview","usage":{"inputTokens":%d,"outputTokens":%d}}}`+"\n",
			k.session, topID, int64(1784303999000)+int64(tick), fields, input, output)
	}
	// The same top-level ID occurs in the fallback, every step and both sessions.
	// Newest timestamp wins for step 0, larger total for step 2, and the stable
	// source key for step 3 (a.jsonl and z.jsonl carry different equal totals).
	mainA := row(fallback, 0, 11, 0) + row(step0, 2, 4, 2) + row(step1, 2, 4, 2) + row(step2, 1, 7, 2) + row(step3, 1, 4, 2)
	mainZ := row(step0, 1, 700, 0) + row(step1, 2, 4, 2) + row(step2, 1, 4, 2) + row(step3, 1, 1, 5) + row(step4, 2, 4, 2)
	children := row(childSame, 2, 4, 2) + row(childCollision, 2, 4, 2)
	want := map[identity][2]int{
		fallback: {11, 0}, step0: {4, 2}, step1: {4, 2}, step2: {7, 2},
		step3: {1, 5}, step4: {4, 2}, childSame: {4, 2}, childCollision: {4, 2},
	}
	for _, order := range []string{"together", "a_then_z", "z_then_a"} {
		t.Run(order, func(t *testing.T) {
			root := testutil.RecycledTempDir(t)
			projects := filepath.Join(root, "projects")
			dir := filepath.Join(projects, "demo")
			opts := portReportOptions(filepath.Join(root, "owned"), []report.SourcePlan{{Agent: model.CodeBuddyCLI, Root: projects}})
			opts.AcceptanceRoot = root
			if err := os.Mkdir(opts.DataDir, 0700); err != nil {
				t.Fatal(err)
			}
			writeA := func() { portWrite(t, filepath.Join(dir, "a.jsonl"), mainA) }
			writeZ := func() {
				portWrite(t, filepath.Join(dir, "z.jsonl"), mainZ)
				portWrite(t, filepath.Join(dir, "z", "subagents", "child.jsonl"), children)
			}
			s := portService(t)
			reopen := func() {
				if err := s.Close(); err != nil {
					t.Fatal(err)
				}
				s = portService(t)
			}
			if order == "together" {
				writeA()
				writeZ()
			} else {
				first, second, firstCount := writeA, writeZ, uint64(5)
				if order == "z_then_a" {
					first, second, firstCount = writeZ, writeA, 7
				}
				first()
				early := codeBuddySummary(t, s, opts, true)
				if early.Totals.Requests != firstCount {
					t.Fatalf("first collection: %+v", early)
				}
				s.Release(early.QueryID)
				reopen()
				second()
			}
			for pass := 0; pass < 2; pass++ {
				summary := codeBuddySummary(t, s, opts, true)
				if summary.Totals.Requests != uint64(len(want)) {
					t.Fatalf("collection %d: %+v", pass, summary)
				}
				portAssertBuckets(t, summary.Totals.Tokens, model.TokenCounts{Input: 39, Output: 17})
				page, err := s.QueryEvents(t.Context(), summary.QueryID, query.EventFilter{})
				if err != nil || len(page.Rows) != len(want) || page.Total != uint64(len(want)) {
					t.Fatalf("merged request detail: %+v, %v", page, err)
				}
				rows := make(map[[2]string]query.EventRow)
				for _, r := range page.Rows {
					rows[[2]string{r.SessionID, r.RecordID}] = r
				}
				for k, counts := range want {
					id := fmt.Sprintf(`["step",%q,%d]`, k.message, k.step)
					if k.step < 0 {
						id = fmt.Sprintf(`["record",%q]`, k.message)
					}
					r, ok := rows[[2]string{k.session, id}]
					if !ok || r.Input.String() != strconv.Itoa(counts[0]) || r.Output.String() != strconv.Itoa(counts[1]) {
						t.Fatalf("pass %d, %s / %s expected %v, got %+v", pass, k.session, id, counts, r)
					}
				}
				s.Release(summary.QueryID)
				if pass == 0 {
					reopen()
				}
			}
			db, err := sqliteengine.OpenReadOnly(filepath.Join(opts.DataDir, "history.db"), time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			var aliases int
			if err := db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM event_aliases WHERE app='codebuddy-cli'`).Scan(&aliases); err != nil || aliases != len(want) {
				t.Fatalf("persisted alias count %d: %v", aliases, err)
			}
			for k := range want {
				scheme, value := "codebuddy-step", fmt.Sprintf(`[%q,%q,%d]`, k.session, k.message, k.step)
				if k.step < 0 {
					scheme, value = "codebuddy-record", fmt.Sprintf(`[%q,%q]`, k.session, k.message)
				}
				var count int
				err := db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM event_aliases WHERE app='codebuddy-cli' AND identity_scheme=? AND identity_value=?`, scheme, value).Scan(&count)
				if err != nil || count != 1 {
					t.Fatalf("persisted alias %s / %s: %d, %v", scheme, value, count, err)
				}
			}
		})
	}
}
