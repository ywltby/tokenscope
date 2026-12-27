package views

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/ywltby/tokenscope/internal/app/controller"
	"github.com/ywltby/tokenscope/internal/app/privacy"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/core/settings"
	"github.com/ywltby/tokenscope/internal/testutil"
	"github.com/ywltby/tokenscope/locales"
)

func readyRoot(t *testing.T, b *Business) *RootView {
	t.Helper()
	path := filepath.Join(testutil.RecycledTempDir(t), "settings.toml")
	g := privacy.NewGate(privacy.Options[Business]{SettingsPath: path, Initialize: func(context.Context) (*Business, error) { return b, nil }})
	if _, err := g.Accept(t.Context()); err != nil {
		t.Fatal(err)
	}
	return NewRoot(RootOptions{Context: t.Context(), Gate: g, Version: func() string { return "v-fixture.7" }})
}

func TestCacheReadCoalescesInvalidationsAndDropsLateValue(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	done := make(chan struct{}, 8)
	var reads atomic.Int32
	a := NewAuxiliary(AuxiliaryOptions{
		Context: t.Context(), Invalidate: func() { done <- struct{}{} },
		ReadCache: func(ctx context.Context) (report.CacheInfo, error) {
			if reads.Add(1) == 1 {
				close(started)
				select {
				case <-ctx.Done():
					return report.CacheInfo{}, ctx.Err()
				case <-release:
				}
				return report.CacheInfo{Files: 1, Events: 6}, nil
			}
			return report.CacheInfo{Files: 2, Events: 7}, nil
		},
	})
	a.LoadCache()
	<-started
	a.LoadCache()
	a.LoadCache()
	close(release)
	for {
		select {
		case <-done:
			s := snapshot(a, &a.cache)
			if s.Busy {
				continue
			}
			if reads.Load() != 2 || s.Revision != 1 || s.Value.Files != 2 || s.Value.Events != 7 || s.Err != nil {
				t.Fatalf("did not replace a stale read exactly once: %+v, reads=%d", s, reads.Load())
			}
			return
		case <-time.After(3 * time.Second):
			t.Fatal("cache invalidation never settled")
		}
	}
}

func TestDashboardKeepsSourceVisibleUntilSaveSucceeds(t *testing.T) {
	v := DashboardView{}
	var refreshes int
	b := &Business{OnQueryChange: func(report.SummaryOptions) { refreshes++ }}
	set := func(saving, enabled bool, err error) {
		v.syncSources(b, controller.SettingsSnapshot{Sources: map[model.AgentKind]controller.SourceSettingState{
			model.Codex: {Enabled: controller.SettingState[bool]{Known: true, Saving: saving, Value: enabled, Err: err}},
		}})
	}
	set(true, false, nil)
	set(false, true, errors.New("rejected"))
	if refreshes != 0 || v.spec.Options.DisabledApps.Contains(model.Codex) {
		t.Fatal("unsaved setting affected dashboard")
	}
	set(false, false, nil)
	set(false, false, nil)
	if refreshes != 1 || !v.spec.Options.DisabledApps.Contains(model.Codex) {
		t.Fatal("confirmed change was not applied once")
	}
}

func TestDashboardAllDisabledHasOnlyAllAppsAndGuidance(t *testing.T) {
	b, f := testUsage(t)
	for _, app := range model.AgentKinds() {
		b.Initial.Options.DisabledApps.Set(app, true)
	}
	f.r.Groups = nil
	f.events = nil
	<-b.Dashboard.SetQuery(b.Initial)
	tt := newViewTester(readyRoot(t, b).Render, 980, 620)
	tt.SetLocale("en")
	present(t, tt, "No apps enabled")
	if n, ok := tt.AccessByRole(ui.RoleRadio, "All apps"); !ok || !n.Checked {
		t.Fatal("all-apps entry missing or deselected")
	}
	for _, app := range model.AgentKinds() {
		if _, ok := tt.AccessByRole(ui.RoleRadio, appName(app)); ok {
			t.Fatalf("disabled filter %v", app)
		}
	}
}

func TestDashboardOnlyShowsEnabledApps(t *testing.T) {
	s := settings.Default()
	s.Sources.Codex = &settings.SourceConfig{Enabled: false}
	b, _ := testUsage(t)
	b.Settings = controller.NewSettingsController(controller.SettingsDeps{
		Load: func() (settings.Settings, error) { return s, nil },
		Save: func(func(*settings.Settings) error) error { return nil },
	})
	<-b.Settings.Refresh()
	var selected *model.AgentKind
	b.OnQueryChange = func(current report.SummaryOptions) { selected = current.Agent }
	tt := newViewTester(readyRoot(t, b).Render, 980, 620)
	tt.SetLocale("en")
	for _, name := range []string{"Codex", model.AntigravityIDEName} {
		if _, ok := tt.AccessByRole(ui.RoleRadio, name); ok {
			t.Errorf("disabled app %q still has a filter", name)
		}
	}
	click(t, tt, "Claude Code")
	tt.Key(0, ui.KeyRight)
	if selected == nil || *selected != model.WorkBuddy {
		t.Fatalf("keyboard selected %v instead of WorkBuddy after hidden Codex", selected)
	}
	click(t, tt, "Settings")
	click(t, tt, "Data sources")
	if _, ok := tt.AccessByRole(ui.RoleSwitch, "Codex"); !ok {
		t.Fatal("disabled app disappeared from settings")
	}
	<-b.Settings.SetSourceEnabled(model.WorkBuddy, false)
	click(t, tt, "Summary")
	if node, ok := tt.AccessByRole(ui.RoleRadio, "All apps"); !ok || !node.Checked || selected != nil {
		t.Fatal("disabling selected app did not restore all enabled apps")
	}
	if _, ok := tt.AccessByRole(ui.RoleRadio, "WorkBuddy"); ok {
		t.Fatal("selected app still in filters after disable")
	}
}

func TestCacheActionRetriesCollectionAndCoalescesExplicitRequests(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var calls, reads, rescans atomic.Int32
	started, release := make(chan struct{}), make(chan struct{})
	errCollect := errors.New("collection unavailable")
	var a *Auxiliary
	a = NewAuxiliary(AuxiliaryOptions{
		Context: ctx, ReadCache: func(context.Context) (report.CacheInfo, error) {
			return report.CacheInfo{Events: uint64(reads.Add(1))}, nil
		}, RefreshUsage: func(ctx context.Context) error {
			switch calls.Add(1) {
			case 1:
				return errCollect
			case 2:
				close(started)
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-release:
				}
			}
			a.LoadCache() // success observer, still inside the collector
			return nil
		},
		Rebuild: func(ctx context.Context) error {
			rescans.Add(1)
			a.LoadCache()
			return nil
		},
	})
	a.LoadCache()
	a.WaitForCache()
	a.RefreshUsage()
	a.WaitForCache()
	s, collecting, retry := a.cacheSnapshot()
	if collecting || !errors.Is(s.Err, errCollect) || retry != cacheRefresh || s.Value.Events != 1 || reads.Load() != 1 {
		t.Fatalf("failed manual collection replaced the known counters or lost retry: %+v", s)
	}
	a.LoadCache()
	a.WaitForCache()
	if s, _, retry := a.cacheSnapshot(); !errors.Is(s.Err, errCollect) || retry != cacheRefresh || s.Value.Events != 2 {
		t.Fatalf("background read masked manual failure: %+v", s)
	}
	a.requestCache(retry)
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("retry did not run the failed operation")
	}
	a.RefreshUsage()
	a.RefreshUsage()
	a.LoadCache()
	close(release)
	a.WaitForCache()
	if s, busy, _ := a.cacheSnapshot(); s.Busy || busy || s.Err != nil || s.Revision != 3 || calls.Load() != 3 || rescans.Load() != 0 {
		t.Fatalf("queued clicks or invalidations published stale results: %+v, collects=%d, rescans=%d", s, calls.Load(), rescans.Load())
	}
	a.Rebuild()
	a.WaitForCache()
	if rescans.Load() != 1 || calls.Load() != 3 {
		t.Fatal("rescan and refresh shared the wrong action")
	}
}

func TestCacheActionCancellationDoesNotPublishOrRestart(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	started := make(chan struct{})
	a := NewAuxiliary(AuxiliaryOptions{Context: ctx,
		ReadCache: func(context.Context) (report.CacheInfo, error) {
			return report.CacheInfo{Events: 10}, nil
		},
		RefreshUsage: func(ctx context.Context) error {
			close(started)
			<-ctx.Done()
			return nil
		},
	})
	a.RefreshUsage()
	<-started
	a.RefreshUsage()
	cancel()
	a.WaitForCache()
	if s, busy, _ := a.cacheSnapshot(); s.Busy || busy || s.Known || s.Err != nil || a.RefreshUsage() {
		t.Fatalf("cancelled action published counts or restarted: %+v", s)
	}
}

func TestCacheRetryThenInvalidationClearsPreviousCollectionError(t *testing.T) {
	var calls, reads int
	var a *Auxiliary
	a = NewAuxiliary(AuxiliaryOptions{Context: t.Context(),
		RefreshUsage: func(context.Context) error {
			calls++
			if calls == 1 {
				return errors.New("manual refresh failed")
			}
			return nil
		},
		ReadCache: func(context.Context) (report.CacheInfo, error) {
			reads++
			if reads == 1 {
				a.LoadCache() // another collection completed after our retry
				return report.CacheInfo{Events: 6}, nil
			}
			return report.CacheInfo{Events: 7}, nil
		},
	})
	a.RefreshUsage()
	a.WaitForCache()
	a.RefreshUsage()
	a.WaitForCache()
	if s, busy, retry := a.cacheSnapshot(); s.Err != nil || busy || retry != cacheIdle || s.Value.Events != 7 || s.Revision != 1 || reads != 2 || calls != 2 {
		t.Fatalf("completed retry and invalidation: %+v, retry=%v, calls=%d, reads=%d", s, retry, calls, reads)
	}
}

func TestCacheReadFailureAfterRescanRetriesOnlyCounters(t *testing.T) {
	var rescans, reads int
	a := NewAuxiliary(AuxiliaryOptions{Context: t.Context(),
		ReadCache: func(context.Context) (report.CacheInfo, error) {
			reads++
			if reads == 1 {
				return report.CacheInfo{}, errors.New("counter read failed")
			}
			return report.CacheInfo{Events: 7}, nil
		},
		Rebuild: func(context.Context) error { rescans++; return nil },
	})
	a.Rebuild()
	a.WaitForCache()
	s, _, retry := a.cacheSnapshot()
	if s.Err == nil {
		t.Fatal("counter failure was not surfaced")
	}
	a.requestCache(retry)
	a.WaitForCache()
	if s, _, _ := a.cacheSnapshot(); rescans != 1 || reads != 2 || s.Err != nil || s.Value.Events != 7 {
		t.Fatalf("failed counter read repeated a successful rescan: rescans=%d reads=%d state=%+v", rescans, reads, s)
	}
}

func TestSettingsSourceResetCancellationAndPersistence(t *testing.T) {
	path := filepath.Join(testutil.RecycledTempDir(t), "settings.toml")
	if err := settings.Update(path, func(s *settings.Settings) error {
		s.Sources.Codex = &settings.SourceConfig{Enabled: false, AutoDiscover: false}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	c := controller.NewSettingsController(controller.SettingsDeps{
		Load:        func() (settings.Settings, error) { return settings.Load(path) },
		Save:        func(fn func(*settings.Settings) error) error { return settings.Update(path, fn) },
		ResetSource: func(agent model.AgentKind) error { return settings.ResetSourceToDefault(path, agent) },
	})
	<-c.Refresh()
	tt := newViewTester(readyRoot(t, &Business{Settings: c}).Render, 980, 620)
	tt.SetLocale("en")
	click(t, tt, "Settings")
	click(t, tt, "Data sources")
	name := present(t, tt, "Automatic read interval")
	for _, app := range []string{"Claude Code", "Codex", "WorkBuddy", "WorkBuddy AI", "Antigravity CLI", "Antigravity IDE 1.16.5", "CodeBuddy CLI", "ZCode", "DeepSeek Harness", "Xiaomi MiMo", "Qoder", "Qoder CN"} {
		n, ok := tt.AccessByRole(ui.RoleSwitch, app)
		if !ok || n.Bounds.Y <= name.Y {
			t.Fatalf("source switch %q: %+v", app, n)
		}
	}
	absent(t, tt, "Auto-discover")
	absent(t, tt, "Add path")
	click(t, tt, "Reset to default")
	click(t, tt, "Cancel")
	got, _ := settings.Load(path)
	if got.SourceConfig(model.Codex).AutoDiscover {
		t.Fatal("cancel wrote settings")
	}
	click(t, tt, "Reset to default")
	click(t, tt, "Confirm reset")
	eventuallyFrame(t, tt, func() bool { _, ok := tt.Find("Reset to default"); return !ok })
	got, _ = settings.Load(path)
	cfg := got.SourceConfig(model.Codex)
	if !cfg.AutoDiscover || cfg.Enabled {
		t.Fatalf("reset changed total switch or left old config: %+v", cfg)
	}
}

func TestSettingsBothConfiguredSourcesHaveSeparateResetControls(t *testing.T) {
	saved := settings.Default()
	zcode, codebuddy := settings.DefaultSourceConfig(), settings.DefaultSourceConfig()
	zcode.AdditionalPaths = []settings.AdditionalSourcePath{{Path: filepath.Join("fixture", "zcode"), Enabled: true}}
	codebuddy.AdditionalPaths = []settings.AdditionalSourcePath{{Path: filepath.Join("fixture", "codebuddy"), Enabled: true}}
	saved.Sources.ZCode, saved.Sources.CodeBuddyCLI = &zcode, &codebuddy
	c := controller.NewSettingsController(controller.SettingsDeps{
		Load: func() (settings.Settings, error) { return saved, nil },
		Save: func(func(*settings.Settings) error) error { return nil },
	})
	<-c.Refresh()
	tt := newViewTester(readyRoot(t, &Business{Settings: c}).Render, 1280, 820)
	tt.SetLocale("en")
	click(t, tt, "Settings")
	click(t, tt, "Data sources")
	resets := map[string]ui.Rect{}
	for _, n := range tt.AccessAll() {
		if n.Role == ui.RoleButton && n.Name == "Reset to default" && !n.Offscreen && !n.Disabled {
			resets[n.Description] = n.Bounds
		}
	}
	for _, label := range []string{"Restore default discovery for CodeBuddy CLI?", "Restore default discovery for ZCode?"} {
		r, ok := resets[label]
		if !ok || r.W <= 0 || r.H <= 0 || len(resets) != 2 {
			t.Fatalf("expected both available app-scoped Reset controls, got %v", resets)
		}
		tt.ClickAt(r.X+r.W/2, r.Y+r.H/2)
		present(t, tt, label)
		click(t, tt, "Cancel")
	}
}

func TestDeepSeekSourceNoticesRenderInBothLocales(t *testing.T) {
	for _, tc := range []struct {
		kind         report.SourceFaultKind
		path, en, zh string
	}{
		{report.FaultDeepSeekHarnessEnvIgnored, "DSH_HOME", "relative path", "相对路径"},
		{report.FaultDeepSeekHarnessSQLiteUnsupported, "C:/fixture/sessions", "SQLite session database", "SQLite 会话库"},
	} {
		rows := []report.SourceStatus{{Agent: model.DeepSeekHarness, Diagnostics: []report.SourceFault{{Kind: tc.kind, Path: tc.path}}}}
		for locale, want := range map[string]string{"en": tc.en, "zh-Hans": tc.zh} {
			items := sourceNotices(locales.In(locale), rows)
			if len(items) != 1 || !strings.Contains(items[0].Text, want) || !strings.Contains(items[0].Text, tc.path) {
				t.Fatalf("%s %s: %+v", locale, tc.kind, items)
			}
		}
	}
}

func TestZCodeSourceNoticesRenderInBothLocales(t *testing.T) {
	const path = "C:/fixture/zcode.sqlite"
	for _, tc := range []struct {
		kind   report.SourceFaultKind
		unit   string
		en, zh string
	}{
		{report.FaultZCodeEnvIgnored, "", "empty or relative", "请改为绝对数据库文件路径"},
		{report.FaultZCodeEnvPreference, "", "takes precedence", "优先采用"},
		{report.FaultNotFile, "", "requires a database file", "需要数据库文件"},
		{report.FaultMissing, "", "database not found", "找不到 ZCode 数据库"},
		{report.FaultUnreadable, "", "Cannot access", "无法访问"},
		{report.FaultZCodeBusy, "", "database is busy", "正在占用"},
		{report.FaultZCodeNoLedger, "", "no request ledger", "缺少请求账本"},
		{report.FaultZCodeLimit, "", "collection limit", "超出采集上限"},
		{report.FaultZCodeLimit, "bytes", "12,345 bytes. The limit is 10,000 bytes", "12,345 字节，上限为 10,000 字节"},
		{report.FaultZCodeLimit, "events", "12,345 requests. The limit is 10,000 requests", "12,345 条请求，上限为 10,000 条"},
		{report.FaultZCodeInvalid, "", "Unable to read", "无法读取"},
		{report.FaultZCodeConflict, "", "copies disagree", "存在冲突"},
		{report.FaultZCodeLegacySession, "", "12,345 older ZCode requests", "12,345 条 ZCode 旧请求"},
		{report.FaultZCodePartial, "", "invalid fields", "字段无效"},
	} {
		fault := report.SourceFault{Kind: tc.kind, Path: path, Unit: tc.unit}
		if tc.unit != "" || tc.kind == report.FaultZCodeLegacySession {
			fault.Actual, fault.Limit = 12345, 10000
		}
		rows := []report.SourceStatus{{Agent: model.ZCode, Diagnostics: []report.SourceFault{fault}}}
		for locale, want := range map[string]string{"en": tc.en, "zh-Hans": tc.zh} {
			items := sourceNotices(locales.In(locale), rows)
			if len(items) != 1 || !strings.Contains(items[0].Text, want) || !strings.Contains(items[0].Text, path) {
				t.Fatalf("%s %s %s: %+v", locale, tc.kind, tc.unit, items)
			}
		}
	}
}

func TestSettingsSourceErrorIsRowScoped(t *testing.T) {
	c := controller.NewSettingsController(controller.SettingsDeps{
		Load: func() (settings.Settings, error) { return settings.Default(), nil },
		Save: func(func(*settings.Settings) error) error { return errors.New("synthetic write failure") },
	})
	<-c.Refresh()
	tt := newViewTester(readyRoot(t, &Business{Settings: c}).Render, 1280, 820)
	tt.SetLocale("en")
	click(t, tt, "Settings")
	click(t, tt, "Data sources")
	target, ok := tt.AccessByRole(ui.RoleSwitch, "Codex")
	if !ok {
		t.Fatal("Codex switch not found")
	}
	tt.ClickAt(target.Bounds.X+target.Bounds.W/2, target.Bounds.Y+target.Bounds.H/2)
	eventuallyFrame(t, tt, func() bool { _, ok := tt.Find("synthetic write failure"); return ok })
	work, _ := tt.AccessByRole(ui.RoleSwitch, "WorkBuddy")
	alerts := 0
	for _, n := range tt.AccessAll() {
		if n.Role == ui.RoleAlert && n.Name == "synthetic write failure" {
			alerts++
			if n.Bounds.Y < target.Bounds.Y || n.Bounds.Y >= work.Bounds.Y {
				t.Fatalf("error appears outside the Codex row: %+v", n)
			}
		}
	}
	if alerts != 1 {
		t.Fatalf("write error rendered %d times", alerts)
	}
	if s := c.Snapshot().Sources[model.Codex]; !s.Enabled.Value || s.Enabled.Err == nil {
		t.Fatalf("switch did not roll back: %+v", s)
	}
}

func TestSettingsPriceReadsOnEntryAndDoesNotBlockNavigation(t *testing.T) {
	called, release := make(chan struct{}, 2), make(chan struct{})
	defer close(release)
	aux := NewAuxiliary(AuxiliaryOptions{Context: t.Context(), ReadPriceTable: func(ctx context.Context) (report.PricingView, error) {
		called <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
		}
		return report.PricingView{}, nil
	}})
	tt := newViewTester(readyRoot(t, &Business{Auxiliary: aux}).Render, 1280, 820)
	tt.SetLocale("en")
	click(t, tt, "Settings")
	select {
	case <-called:
		t.Fatal("price table loaded before entry")
	default:
	}
	click(t, tt, "Pricing")
	<-called
	click(t, tt, "About")
	present(t, tt, "v-fixture.7")
}

func TestLegacyIDEStatusLocalized(t *testing.T) {
	rows := []report.SourceStatus{{Agent: model.AntigravityIDE, Diagnostics: []report.SourceFault{{Kind: report.FaultLegacyIDEUnavailable}}}}
	for _, locale := range []string{"en", "zh-Hans"} {
		m := locales.In(locale)
		items := sourceNotices(m, rows)
		if len(items) != 1 || items[0].Text != m.LegacyIDEUnavailable(model.AntigravityIDEName) || !strings.Contains(items[0].Text, "1.16.5") {
			t.Fatalf("unexpected %s installation notice: %+v", locale, items)
		}
	}
}

func TestLegacyIDEConfirmBeforeSave(t *testing.T) {
	for _, fail := range []bool{false, true} {
		var saved, scans atomic.Int32
		c := controller.NewSettingsController(controller.SettingsDeps{
			Load: func() (settings.Settings, error) { return settings.Default(), nil },
			Save: func(apply func(*settings.Settings) error) error {
				saved.Add(1)
				if fail {
					return errors.New("IDE save failed")
				}
				s := settings.Default()
				return apply(&s)
			},
		})
		<-c.Refresh()
		tt := newViewTester(readyRoot(t, &Business{Settings: c, CollectLegacyIDE: func() { scans.Add(1) }}).Render, 980, 620)
		tt.SetLocale("en")
		click(t, tt, "Settings")
		click(t, tt, "Data sources")
		toggle := func() {
			n, ok := tt.AccessByRole(ui.RoleSwitch, "Antigravity IDE 1.16.5")
			if !ok {
				t.Fatal("missing legacy IDE switch")
			}
			tt.ClickAt(n.Bounds.X+n.Bounds.W/2, n.Bounds.Y+n.Bounds.H/2)
		}
		toggle()
		present(t, tt, "Enable usage tracking for Antigravity IDE 1.16.5?")
		click(t, tt, "Cancel")
		if saved.Load() != 0 || scans.Load() != 0 || c.Snapshot().Sources[model.AntigravityIDE].Enabled.Value {
			t.Fatal("cancel wrote settings or started collection")
		}
		toggle()
		click(t, tt, "Enable and read")
		eventuallyFrame(t, tt, func() bool {
			s := c.Snapshot().Sources[model.AntigravityIDE].Enabled
			if fail {
				return s.Err != nil && !s.Saving && !s.Value
			}
			return s.Value && !s.Saving && scans.Load() == 1
		})
		if saved.Load() != 1 || fail && scans.Load() != 0 {
			t.Fatalf("save=%d, scans=%d", saved.Load(), scans.Load())
		}
		if !fail {
			toggle()
			eventuallyFrame(t, tt, func() bool { return saved.Load() == 2 && !c.Snapshot().Sources[model.AntigravityIDE].Enabled.Saving })
			if scans.Load() != 1 {
				t.Fatal("disable scanned again")
			}
			toggle()
			present(t, tt, "Enable usage tracking for Antigravity IDE 1.16.5?")
		}
	}
}
