package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/collectionstatus"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/query"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/core/settings"
	"github.com/ywltby/tokenscope/internal/core/source/discovery"
	"github.com/ywltby/tokenscope/internal/testutil"
)

// history_collection.rs, rebuild_source_contract.rs, cache_source_identity.rs:
// actual source files disappear, truncate, return with different observations,
// and move between source plans. The historical union is never replaced by the
// current scan or the cache-reset operation.
func TestPortCollectionSourceChangesAndRebuildPreserveFacts(t *testing.T) {
	ctx := context.Background()
	root := testutil.RecycledTempDir(t)
	data, firstRoot := filepath.Join(root, "data"), filepath.Join(root, "source-a")
	nextRoot := filepath.Join(root, "source-b")
	first := filepath.Join(firstRoot, "project-a", "first.jsonl")
	withdrawn := filepath.Join(firstRoot, "project-b", "withdrawn.jsonl")
	project := filepath.ToSlash(filepath.Join(root, "work", "project"))
	portWrite(t, first, portClaudeLine("one", 100, project))
	portWrite(t, withdrawn, portClaudeLine("two", 200, project))
	portWrite(t, filepath.Join(nextRoot, "project-c", "third.jsonl"), portClaudeLine("four", 400, project))

	s := report.NewService(report.ServiceConfig{Tracker: collectionstatus.New()})
	t.Cleanup(func() { _ = s.Close() })
	opts := portReportOptions(data, []report.SourcePlan{{Agent: model.ClaudeCode, Root: firstRoot}})
	assert := func(service *report.Service, in report.SummaryOptions, requests uint64, input string) report.SummaryReport {
		t.Helper()
		got, err := service.Summary(ctx, in)
		if err != nil || got.Totals.Requests != requests || got.Totals.Tokens.Input.String() != input {
			t.Fatalf("case requests=%d input=%s got %+v err=%v", requests, input, got.Totals, err)
		}
		if !service.Release(got.QueryID) {
			t.Fatal("release failed")
		}
		return got
	}
	assert(s, opts, 2, "300")
	// Moving the synthetic file out of the discovery tree simulates source
	// deletion without permanently removing any fixture.
	if err := os.Rename(withdrawn, filepath.Join(root, "withdrawn.safe")); err != nil {
		t.Fatal(err)
	}
	portWrite(t, first, "")
	assert(s, opts, 2, "300")
	portWrite(t, first, portClaudeLine("three", 300, project))
	assert(s, opts, 3, "600")

	off := opts
	off.SourcePlans = []report.SourcePlan{}
	if _, err := s.RebuildCache(ctx, off); err != nil {
		t.Fatal(err)
	}
	assert(s, off, 3, "600")
	alternate := opts
	alternate.SourcePlans = []report.SourcePlan{{Agent: model.ClaudeCode, Root: nextRoot}}
	cache, err := s.RebuildCache(ctx, alternate)
	if err != nil || cache.Events != 4 || cache.Files != 1 {
		t.Fatalf("rebuild custom root &= active file list: %+v %v", cache, err)
	}
	assert(s, alternate, 4, "1000")
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	restarted := report.NewService(report.ServiceConfig{Tracker: collectionstatus.New()})
	t.Cleanup(func() { _ = restarted.Close() })
	assert(restarted, opts, 4, "1000")
}

func TestPortSourceResolutionUsesInjectedAnchors(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	claude := filepath.Join(root, "claude", "projects")
	codex := filepath.Join(root, "codex", "sessions")
	if err := os.MkdirAll(claude, 0700); err != nil {
		t.Fatal(err)
	}
	cfg := discovery.Context{Home: root, DefaultRoots: map[model.AgentKind][]string{
		model.ClaudeCode: {claude}, model.Codex: {codex},
	}}
	for i := 0; i < 5; i++ {
		before := time.Now()
		got := discovery.Resolve(cfg, settings.Default())
		latency := time.Since(before)
		if len(got.Roots) != 2 || got.Roots[0].State != discovery.Ready || got.Roots[1].State != discovery.Missing {
			t.Fatalf("root observation %d = %+v", i, got)
		}
		t.Logf("injected root resolution %d: %s", i, latency)
	}
}

// settings_transactions.rs compares the consent-only write surface. Revision
// 7 requires paired consent, but legacy migration timing and rollback contract
// keep the same expectations here.
func TestPortConsentTransactionsProtectOriginalSettings(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	path := filepath.Join(root, "state", "settings.toml")
	legacy := filepath.Join(filepath.Dir(path), "settings.json")
	portWrite(t, legacy, `{"price_auto_sync":false,"close_action":"minimize","sources":{"claude":{"enabled":false,"dir":"D:/synthetic/claude"}}}`)
	initial, err := os.ReadFile(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := settings.ReadConsent(path); got != settings.ConsentMissing || err != nil {
		t.Fatalf("legacy JSON was treated as consent: %s %v", got, err)
	}
	if now, err := os.ReadFile(legacy); err != nil || !bytes.Equal(now, initial) {
		t.Fatalf("before consent legacy changed: %s %v", now, err)
	}

	setterEntered, releaseSetter := make(chan struct{}), make(chan struct{})
	setterDone, acceptDone := make(chan error, 1), make(chan error, 1)
	go func() {
		setterDone <- settings.Update(path, func(s *settings.Settings) error {
			close(setterEntered)
			<-releaseSetter
			q := "quit"
			s.CloseAction = &q
			return nil
		})
	}()
	<-setterEntered
	go func() { acceptDone <- settings.AcceptPrivacyPolicy(path) }()
	close(releaseSetter)
	if err := errors.Join(<-setterDone, <-acceptDone); err != nil {
		t.Fatal(err)
	}
	s, err := settings.Load(path)
	if err != nil || s.PriceAutoSync || s.CloseAction == nil || *s.CloseAction != "quit" ||
		s.SourceConfig(model.ClaudeCode).Enabled || !s.PrivacyPolicyAccepted || !s.UserAgreementAccepted {
		t.Fatalf("concurrent settings/accept clobbered data: %+v %v", s, err)
	}
	if got, err := settings.ReadConsent(path); got != settings.ConsentGranted || err != nil {
		t.Fatalf("saved paired consent=%s/%v", got, err)
	}
	if copied, err := os.ReadFile(legacy + ".bak"); err != nil || !bytes.Equal(copied, initial) {
		t.Fatalf("legacy backup changed: %s %v", copied, err)
	}
	if _, err := os.Stat(legacy); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("legacy file wasn't renamed: %v", err)
	}

	bad := filepath.Join(root, "corrupt", "settings.toml")
	badLegacy := filepath.Join(filepath.Dir(bad), "settings.json")
	const invalid = `{"price_auto_sync": true, "broken"`
	portWrite(t, badLegacy, invalid)
	if err := settings.AcceptPrivacyPolicy(bad); err == nil {
		t.Fatal("corrupt legacy settings were accepted")
	}
	if stored, err := os.ReadFile(badLegacy); err != nil || string(stored) != invalid {
		t.Fatalf("corrupt source overwritten: %q %v", stored, err)
	}
	if consent, err := settings.ReadConsent(bad); err != nil || consent != settings.ConsentMissing {
		t.Fatalf("failed write authorized business: %s/%v", consent, err)
	}
}

const portRestartFixture = "TOKENSCOPE_TEST_QUERY_RESTART_FIXTURE"
const portRestartCursor = "TOKENSCOPE_TEST_QUERY_RESTART_CURSOR"

func TestPortQueryCursorCannotCrossProcessRestart(t *testing.T) {
	if fixture, child := os.LookupEnv(portRestartFixture); child {
		portQueryCursorRestartChild(t, fixture)
		return
	}
	t.Setenv(portRestartCursor, "")
	root := testutil.RecycledTempDir(t)
	native := filepath.Join(root, "claude")
	logPath := filepath.Join(native, "project", "session.jsonl")
	lines := portClaudeLine("one", 100, root) + portClaudeLine("two", 101, root)
	portWrite(t, logPath, lines)
	opts := portReportOptions(filepath.Join(root, "owned"), []report.SourcePlan{{Agent: model.ClaudeCode, Root: native}})
	ctx := context.Background()
	s := report.NewService(report.ServiceConfig{Tracker: collectionstatus.New()})
	defer s.Close()
	h, err := s.QueryBegin(ctx, opts, true)
	if err != nil {
		t.Fatal(err)
	}
	limit := 1
	rows, err := s.QueryEvents(ctx, h.QueryID, query.EventFilter{Limit: &limit})
	if err != nil || len(rows.Rows) != 1 || rows.Total != 2 || rows.Rows[0].Input.String() != "101" {
		t.Fatalf("first process=%+v/%v", rows, err)
	}
	cursor := rows.Rows[0].Cursor
	second, err := s.QueryBegin(ctx, opts, true)
	if err != nil || h.QueryID == second.QueryID {
		t.Fatalf("same-process query IDs not distinct: %+v %+v %v", h, second, err)
	}
	if _, err := s.QueryEvents(ctx, second.QueryID, query.EventFilter{Before: &cursor}); !errors.Is(err, query.ErrQueryExpired) {
		t.Fatalf("same-process foreign cursor accepted: %v", err)
	}
	project := root
	if _, err := s.QueryEvents(ctx, h.QueryID, query.EventFilter{Before: &cursor, Project: &project}); !errors.Is(err, query.ErrQueryExpired) {
		t.Fatalf("wrong drill cursor accepted: %v", err)
	}
	v1 := `{"ts":"2026-07-17T16:00:04Z","rid":"","seq":0}`
	if _, err := s.QueryEvents(ctx, h.QueryID, query.EventFilter{Before: &v1}); err == nil ||
		(!errors.Is(err, query.ErrQueryExpired) && !strings.Contains(err.Error(), "游标格式非法")) {
		t.Fatalf("v1 cursor must be rejected explicitly: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	newLine := strings.Replace(portClaudeLine("new", 102, root), "15:00:00Z", "15:01:00Z", 1)
	portWrite(t, logPath, lines+newLine)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	child := exec.Command(exe, "-test.run=^TestPortQueryCursorCannotCrossProcessRestart$", "-test.v")
	for _, env := range os.Environ() {
		name, _, _ := strings.Cut(env, "=")
		if !strings.HasPrefix(strings.ToUpper(name), "TOKENSCOPE_") {
			child.Env = append(child.Env, env)
		}
	}
	child.Env = append(child.Env, portRestartFixture+"="+root, portRestartCursor+"="+cursor)
	out, err := child.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "separate-process stale cursor rejected") {
		t.Fatalf("child failed: %v %s", err, out)
	}
}

func portQueryCursorRestartChild(t *testing.T, root string) {
	// Only the ordinary .tmp/ts-go-* fixture created by the parent may be
	// opened. The child never trusts an injected arbitrary filesystem root.
	clean, err := filepath.Abs(root)
	parent := testutil.GoFixtureParent(portCheckoutRoot(t))
	if err != nil || root != clean || !strings.HasPrefix(filepath.Base(root), "ts-go-") ||
		!strings.EqualFold(filepath.Dir(root), parent) {
		t.Fatal("invalid child fixture")
	}
	pinned, err := filepath.EvalSymlinks(root)
	if err != nil || !strings.EqualFold(pinned, clean) {
		t.Fatal("redirected child fixture")
	}
	ctx := context.Background()
	opts := portReportOptions(filepath.Join(root, "owned"), []report.SourcePlan{{Agent: model.ClaudeCode, Root: filepath.Join(root, "claude")}})
	opts.AcceptanceRoot = root
	s := report.NewService(report.ServiceConfig{Tracker: collectionstatus.New()})
	defer s.Close()
	h, err := s.QueryBegin(ctx, opts, true)
	if err != nil {
		t.Fatal(err)
	}
	stale := os.Getenv(portRestartCursor)
	if stale == "" {
		t.Fatal("missing parent cursor")
	}
	if _, err := s.QueryEvents(ctx, h.QueryID, query.EventFilter{Before: &stale}); !errors.Is(err, query.ErrQueryExpired) {
		t.Fatalf("stale parent cursor err=%v", err)
	}
	limit := 1
	first, err := s.QueryEvents(ctx, h.QueryID, query.EventFilter{Limit: &limit})
	if err != nil || first.Total != 3 || len(first.Rows) != 1 || first.Rows[0].Input.String() != "102" {
		t.Fatalf("fresh child session=%+v/%v", first, err)
	}
	second, err := s.QueryEvents(ctx, h.QueryID, query.EventFilter{Limit: &limit, Before: &first.Rows[0].Cursor})
	if err != nil || second.Total != 3 || len(second.Rows) != 1 || second.Rows[0].RowID == first.Rows[0].RowID || second.Rows[0].Input.String() != "101" {
		t.Fatalf("fresh child continuation=%+v/%v", second, err)
	}
	t.Log("separate-process stale cursor rejected")
}

func portReportOptions(data string, plans []report.SourcePlan) report.SummaryOptions {
	tz := "UTC"
	return report.SummaryOptions{DataDir: data, Timezone: &tz, AsOf: portFrozenClock,
		SourcePlans: plans, By: aggregate.ByModel, Trigger: report.Manual}
}

func portClaudeLine(id string, input int, project string) string {
	return fmt.Sprintf("{\"type\":\"assistant\",\"timestamp\":\"2026-07-11T15:00:00Z\",\"sessionId\":\"s\",\"cwd\":%q,\"message\":{\"id\":%q,\"model\":\"claude-sonnet-4-5\",\"usage\":{\"input_tokens\":%d,\"output_tokens\":1}}}\n", project, id, input)
}

func TestPortReportTimeRangeKeepsSummaryAndPagesInOneFrozenSelection(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	claude := filepath.Join(root, "claude")
	makeLine := func(id, ts string, input int) string {
		return strings.Replace(portClaudeLine(id, input, root), "2026-07-11T15:00:00Z", ts, 1)
	}
	portWrite(t, filepath.Join(claude, "project", "logs.jsonl"), makeLine("before", "2026-07-10T23:59:59Z", 500)+
		makeLine("start", "2026-07-11T00:00:00Z", 2)+makeLine("end", "2026-07-11T23:59:59Z", 7)+makeLine("after", "2026-07-12T00:00:00Z", 900))
	ctx := context.Background()
	s := report.NewService(report.ServiceConfig{Tracker: collectionstatus.New()})
	t.Cleanup(func() { _ = s.Close() })
	opts := portReportOptions(filepath.Join(root, "owned"), []report.SourcePlan{{Agent: model.ClaudeCode, Root: claude}})
	from, to := "2026-07-11", "2026-07-11"
	opts.Range.From, opts.Range.To = &from, &to
	h, err := s.QueryBegin(ctx, opts, true)
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.QuerySummary(ctx, h.QueryID)
	if err != nil || got.Totals.Requests != 2 || got.Totals.Tokens.Input.String() != "9" || got.Range == nil {
		t.Fatalf("range summary=%+v / %v", got, err)
	}
	rows, err := s.QueryEvents(ctx, h.QueryID, query.EventFilter{})
	if err != nil || rows.Total != 2 || len(rows.Rows) != 2 || rows.Rows[0].RecordID != "end" || rows.Rows[1].RecordID != "start" {
		t.Fatalf("range page=%+v / %v", rows, err)
	}
	encoded, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	var roundTrip report.SummaryReport
	if err := json.Unmarshal(encoded, &roundTrip); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(roundTrip.Groups, got.Groups) || !reflect.DeepEqual(roundTrip.DataGroups(), got.DataGroups()) {
		t.Errorf("summary round trip changed the rows or their role: data=%d/%d", len(roundTrip.DataGroups()), len(got.DataGroups()))
	}

	if !reflect.DeepEqual(roundTrip.Totals, got.Totals) {
		t.Fatalf("summary round trip changed exact totals %+v to %+v", got.Totals, roundTrip.Totals)
	}
	bad := "nonsense"
	opts.Range.From = &bad
	if _, err := s.QueryBegin(ctx, opts, false); err == nil {
		t.Fatal("invalid range accepted")
	}
}

func portCheckoutRoot(t *testing.T) string {
	t.Helper()
	current, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for directory := current; ; directory = filepath.Dir(directory) {
		if marker, err := os.ReadFile(filepath.Join(directory, "go.mod")); err == nil {
			line, _, _ := strings.Cut(string(marker), "\n")
			if strings.TrimSpace(line) == "module github.com/ywltby/tokenscope" {
				return directory
			}
		}
		if directory == filepath.Dir(directory) {
			t.Fatal("working directory is outside the TokenScope checkout")
		}
	}
}
