package views

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/ywltby/tokenscope/internal/app/controller"
	"github.com/ywltby/tokenscope/internal/core/ccsimport"
	"github.com/ywltby/tokenscope/internal/core/history"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/modelsdev"
	"github.com/ywltby/tokenscope/internal/core/openrouter"
	"github.com/ywltby/tokenscope/internal/core/pricing"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/core/settings"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestTokenColorsAndLanguagePersistAndReset(t *testing.T) {
	path := filepath.Join(testutil.RecycledTempDir(t), "settings.toml")
	load := func() (settings.Settings, error) { return settings.Load(path) }
	prefs := controller.NewSettingsController(controller.SettingsDeps{Load: load, Save: func(fn func(*settings.Settings) error) error { return settings.Update(path, fn) }})
	<-prefs.Refresh()
	tt := newViewTester(readyRoot(t, &Business{Settings: prefs}).Render, 980, 620)
	tt.SetLocale("en")
	click(t, tt, "Settings")
	click(t, tt, "Appearance")
	if well, ok := tt.AccessByRole(ui.RoleColorWell, "Input"); !ok || well.Value != "#4c8df6" {
		t.Fatalf("missing default input color: %+v", well)
	}
	well, _ := tt.AccessByRole(ui.RoleColorWell, "Input")
	tt.ClickAt(well.Bounds.X+12, well.Bounds.Y+12)
	hex, ok := tt.AccessByRole(ui.RoleTextField, "Hex")
	if !ok {
		t.Fatal("native color picker has no named hex field")
	}
	tt.ClickAt(hex.Bounds.X+30, hex.Bounds.Y+12)
	tt.Key(ui.Ctrl, ui.KeyA)
	tt.Type("#123456")
	eventuallyFrame(t, tt, func() bool {
		return prefs.Snapshot().TokenColors.Value[0] == "#123456" && !prefs.Snapshot().TokenColors.Saving
	})
	tt.Key(0, ui.KeyEscape)
	saved, err := load()
	if err != nil || saved.UI.TokenColors["input"] != "#123456" {
		t.Fatalf("color was not persisted: %+v %v", saved.UI, err)
	}
	click(t, tt, "Reset colors")
	eventuallyFrame(t, tt, func() bool {
		return prefs.Snapshot().TokenColors.Value[0] == "" && !prefs.Snapshot().TokenColors.Saving
	})
	saved, err = load()
	if err != nil || len(saved.UI.TokenColors) != 0 {
		t.Fatalf("reset did not persist: %+v %v", saved.UI, err)
	}
	click(t, tt, "General")
	click(t, tt, "Language")
	click(t, tt, "简体中文")
	eventuallyFrame(t, tt, func() bool { _, ok := tt.Find("通用"); return ok })
	eventuallyFrame(t, tt, func() bool { return prefs.Snapshot().Language.Value == "zh-Hans" && !prefs.Snapshot().Language.Saving })
	saved, err = load()
	if err != nil || saved.Language == nil || *saved.Language != "zh-CN" {
		t.Fatalf("language not persisted: %+v %v", saved, err)
	}
}

func TestPricingBannerSeparatesUnavailableMissingAndPartial(t *testing.T) {
	for _, tc := range []struct {
		name, message string
		status        pricing.PricingStatus
		readErr       error
		sync          bool
	}{
		{"unavailable", "Pricing status unavailable · read error", pricing.PricingStatus{}, errors.New("read error"), false},
		{"missing", "No usable pricing. Sync online to estimate cost.", pricing.PricingStatus{NeedsSync: true}, nil, false},
		{"supplement", "models.dev is not ready. Existing prices are still used.", pricing.PricingStatus{HasAnyPricing: true, NeedsSync: true, OpenRouterAvailable: true}, nil, false},
		{"partial", "Some price sources did not sync. Available prices are still used.", pricing.PricingStatus{HasAnyPricing: true}, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := controller.NewResources(controller.ResourcesDeps{Context: t.Context(),
				ReadPricingStatus: func(context.Context) (pricing.PricingStatus, error) { return tc.status, tc.readErr },
				ReadSourceStatus:  func(context.Context) ([]report.SourceStatus, error) { return nil, nil },
				SyncModelsDev:     func(context.Context) (modelsdev.SyncReport, error) { return modelsdev.SyncReport{}, nil },
				SyncOpenRouter: func(context.Context) (openrouter.SyncReport, error) {
					return openrouter.SyncReport{}, errors.New("synthetic sync failure")
				},
			})
			<-r.ReadPricingStatus()
			if tc.sync {
				<-r.SyncPricing()
			}
			tt := newViewTester(readyRoot(t, &Business{Resources: r}).Render, 980, 620)
			tt.SetLocale("en")
			present(t, tt, tc.message)
			if tc.sync || tc.readErr != nil {
				present(t, tt, "Retry")
			}
		})
	}
}

func TestDashboardRequestAndDailyRollupRemainDistinct(t *testing.T) {
	b, _ := testUsage(t)
	v := readyRoot(t, b)
	tt := newViewTester(v.Render, 980, 620)
	tt.SetLocale("en")
	for i := 0; i < 4; i++ {
		tt.Scroll(260, 560, 0, 290)
	}
	for _, label := range []string{"CCS daily total", "Covered by a CCS daily total", "Codex · CCS", "daily/model", "raw/model"} {
		if !tt.HasText(label) {
			t.Fatalf("mixed rows missing %q: %v", label, tt.Texts())
		}
	}
}

func TestPriceSectionRetainsScrollAnchorAcrossRefreshAndNavigation(t *testing.T) {
	var calls atomic.Int32
	aux := NewAuxiliary(AuxiliaryOptions{Context: t.Context(), ReadPriceTable: func(context.Context) (report.PricingView, error) {
		entries := make([]pricing.PricingEntry, 480)
		read := calls.Add(1)
		for i := range entries {
			idx := i
			if read > 1 {
				idx = len(entries) - i - 1
			}
			entries[i] = pricing.PricingEntry{Source: "models.dev", Prefix: fmt.Sprintf("fixture-%03d", idx)}
		}
		return report.PricingView{Entries: entries}, nil
	}})
	v := readyRoot(t, &Business{Auxiliary: aux})
	tt := newViewTester(v.Render, 980, 620)
	tt.SetLocale("en")
	click(t, tt, "Settings")
	click(t, tt, "Pricing")
	eventuallyFrame(t, tt, func() bool { return tt.HasText("fixture-000") })
	rect, ok := tt.Find("fixture-001")
	if !ok {
		t.Fatal("price row unavailable")
	}
	tt.Scroll(rect.X+4, rect.Y+4, 0, 920)
	var anchor string
	for _, n := range tt.AccessAll() {
		if n.Role == ui.RoleText && strings.HasPrefix(n.Name, "fixture-") && n.Bounds.H > 0 {
			anchor = n.Name
			break
		}
	}
	if anchor == "" || anchor == "fixture-000" {
		t.Fatalf("vertical scroll did not reach more prices: %s", anchor)
	}
	rev := snapshot(aux, &aux.price).Revision
	click(t, tt, "Refresh")
	eventuallyFrame(t, tt, func() bool { return snapshot(aux, &aux.price).Revision > rev })
	present(t, tt, anchor)
	click(t, tt, "Summary")
	click(t, tt, "Settings")
	r := present(t, tt, anchor)
	if r.Y < 0 || r.Y >= 620 {
		t.Fatalf("lost the price anchor after navigation: %v", r)
	}
}

func TestCCSExplicitPreviewCancelAndCommit(t *testing.T) {
	started, discarded, committed := make(chan string, 2), make(chan string, 2), make(chan string, 2)
	removed := model.BigTokenCounts{}.AddCounts(model.TokenCounts{Input: 12300, Output: 30})
	delta := model.TokenCounts{CacheWrite: 5050}.ToBig()
	var previews atomic.Int32
	aux := NewAuxiliary(AuxiliaryOptions{Context: t.Context(), CCSPath: "fixture/cc-switch.db",
		PreviewCCS: func(_ context.Context, tz string) (ccsimport.ImportPreview, error) {
			started <- tz
			p := ccsimport.ImportPreview{PlanID: "fixture-plan", WouldInsert: 3, RequestsImportable: 6006,
				WouldUpdate: 2, WouldCorrect: 2, WouldUnchanged: 1, WouldMerge: 1, WouldRemoveTokens: removed}
			if previews.Add(1) == 1 {
				p.WouldDecreaseTokens = delta
			} else {
				p.WouldIncreaseTokens = delta
			}
			return p, nil
		},
		DiscardCCS: func(id string) { discarded <- id },
		CommitCCS: func(_ context.Context, id string, _ history.RollupConflictPolicy, _ bool) (ccsimport.ImportReport, error) {
			committed <- id
			return ccsimport.ImportReport{RequestsInserted: 3, RequestsMerged: 1, RemovedTokens: removed,
				RequestsUpdated: 2, RequestsCorrected: 2, IncreasedTokens: delta}, nil
		},
	})
	tt := newViewTester(readyRoot(t, &Business{Auxiliary: aux}).Render, 1280, 820)
	tt.SetLocale("en")
	click(t, tt, "Settings")
	click(t, tt, "Usage data")
	if len(started)+len(committed) != 0 {
		t.Fatal("merely displaying CCS path imported anything")
	}
	click(t, tt, "Import usage from CCS")
	eventuallyFrame(t, tt, func() bool { return tt.HasText("Importable 6,006") })
	present(t, tt, "Proxy corrections planned 2 · Token change −5,050")
	present(t, tt, "Non-cached input 0 · Output 0 · Cache write −5,050 · Cache read 0")
	if !tt.HasText("Duplicate records to merge 1 · Tokens to remove 12,330") {
		t.Error("preview omitted the history reduction")
	}
	tt.SetLocale("zh-Hans")
	present(t, tt, "预计合并 1 条重复历史记录，减少 12,330 token")
	present(t, tt, "预计更正 2 条代理请求，用量变化 −5,050 token")
	present(t, tt, "非缓存输入 0 · 输出 0 · 缓存写 −5,050 · 缓存命中 0")
	tt.SetLocale("en")
	if got := <-started; got != "local" {
		t.Fatalf("default zone %s", got)
	}
	click(t, tt, "Cancel")
	if got := <-discarded; got != "fixture-plan" || len(committed) != 0 {
		t.Fatalf("cancel committed or discarded wrong plan: %s", got)
	}
	click(t, tt, "Import usage from CCS")
	eventuallyFrame(t, tt, func() bool { return tt.HasText("Importable 6,006") })
	present(t, tt, "Proxy corrections planned 2 · Token change +5,050")
	present(t, tt, "Non-cached input 0 · Output 0 · Cache write +5,050 · Cache read 0")
	click(t, tt, "Confirm import")
	eventuallyFrame(t, tt, func() bool { return tt.HasText("Import complete: 3 new") })
	present(t, tt, "Proxy corrections applied 2 · Token change +5,050")
	present(t, tt, "Non-cached input 0 · Output 0 · Cache write +5,050 · Cache read 0")
	if !tt.HasText("Duplicate records merged 1 · Tokens removed 12,330") {
		t.Error("receipt omitted the history reduction")
	}
	tt.SetLocale("zh-Hans")
	present(t, tt, "已合并 1 条重复历史记录，减少 12,330 token")
	present(t, tt, "已更正 2 条代理请求，用量变化 +5,050 token")
	present(t, tt, "非缓存输入 0 · 输出 0 · 缓存写 +5,050 · 缓存命中 0")
	select {
	case got := <-committed:
		if got != "fixture-plan" {
			t.Fatal(got)
		}
	case <-time.After(time.Second):
		t.Fatal("missing explicit commit")
	}
}

func TestManualPriceSyncReplacesOpenedPriceDataset(t *testing.T) {
	var reads atomic.Int32
	res := controller.NewResources(controller.ResourcesDeps{Context: t.Context(),
		ReadPricingStatus: func(context.Context) (pricing.PricingStatus, error) {
			return pricing.PricingStatus{HasAnyPricing: true}, nil
		},
		ReadSourceStatus: func(context.Context) ([]report.SourceStatus, error) { return nil, nil },
		SyncModelsDev:    func(context.Context) (modelsdev.SyncReport, error) { return modelsdev.SyncReport{Count: 1}, nil },
		SyncOpenRouter: func(context.Context) (openrouter.SyncReport, error) {
			return openrouter.SyncReport{}, errors.New("synthetic partial sync")
		},
	})
	aux := NewAuxiliary(AuxiliaryOptions{Context: t.Context(), ReadPriceTable: func(context.Context) (report.PricingView, error) {
		id := fmt.Sprintf("table-revision-%d", reads.Add(1))
		return report.PricingView{Entries: []pricing.PricingEntry{{Prefix: id, Source: "models.dev"}}}, nil
	}})
	tt := newViewTester(readyRoot(t, &Business{Resources: res, Auxiliary: aux}).Render, 1280, 820)
	tt.SetLocale("en")
	click(t, tt, "Settings")
	click(t, tt, "Pricing")
	eventuallyFrame(t, tt, func() bool { return tt.HasText("table-revision-1") })
	click(t, tt, "Sync prices")
	eventuallyFrame(t, tt, func() bool { return tt.HasText("table-revision-2") })
}
