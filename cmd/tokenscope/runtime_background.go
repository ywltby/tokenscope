package main

import (
	"context"
	"time"

	"github.com/ywltby/tokenscope/internal/app/controller"
	"github.com/ywltby/tokenscope/internal/core/collectionstatus"
	"github.com/ywltby/tokenscope/internal/core/modelsdev"
	"github.com/ywltby/tokenscope/internal/core/query"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/core/settings"
	"github.com/ywltby/tokenscope/internal/core/timeutil"
)

func signal(c chan struct{}) {
	select {
	case c <- struct{}{}:
	default:
	}
}

func (r *businessRuntime) dashboardPublished(spec controller.QuerySpec, h query.QueryHandle, summary report.SummaryReport) {
	if summary.HistoryOnly {
		select {
		case r.startupScan <- h.QueryID:
		case <-r.ctx.Done():
		}
	}
	if len(summary.DataGroups()) != 0 {
		r.savePreview(spec.Options, h, summary.Totals)
		r.service.WarmGroups(r.ctx, h.QueryID)
	}
}

func (r *businessRuntime) collectStartup(id string) {
	o, err := r.options(r.base)
	var scan *report.CollectionSnapshot
	if err == nil {
		o.Trigger = report.Startup
		scan, err = r.service.CollectSnapshot(r.ctx, o)
	}
	if r.ctx.Err() != nil {
		return
	}
	if err != nil {
		r.logger.Logger.Warn("启动采集失败", "error", err)
		// The tracker already supplies a retry for failures inside a run.
		// Settings or path errors can occur before the tracker starts.
		if r.business.Collection().Phase == collectionstatus.Failed {
			return
		}
	}
	r.business.Dashboard.FinishStartup(id, scan, err)
}

func (r *businessRuntime) collectLoop() {
	first := true
	for r.ctx.Err() == nil {
		s, _ := r.load()
		seconds, _ := settings.ResolveCollectIntervalSecs(s.CollectIntervalSecs)
		delay := time.Duration(seconds) * time.Second
		if first {
			delay = min(delay, 30*time.Second)
		}
		timer := time.NewTimer(delay)
		select {
		case <-r.ctx.Done():
			timer.Stop()
			return
		case <-r.collectWake:
			timer.Stop()
			first = false
			continue
		case id := <-r.startupScan:
			timer.Stop()
			r.collectStartup(id)
			first = false
			continue
		case <-timer.C:
		}
		first = false
		r.collectScheduled()
	}
}

// collectScheduled performs a timer tick regardless of the visible page.
func (r *businessRuntime) collectScheduled() {
	o, err := r.options(r.base)
	if err != nil {
		r.logger.Logger.Warn("跳过定时采集", "error", err)
		return
	}
	o.Trigger = report.Auto
	if _, _, err := r.service.CollectOnly(r.ctx, o); err != nil && r.ctx.Err() == nil {
		r.logger.Logger.Warn("定时采集失败", "error", err)
	}
}

func sleepContext(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (r *businessRuntime) priceLoop() {
	if !sleepContext(r.ctx, 2*time.Minute) {
		return
	}
	for r.ctx.Err() == nil {
		s, err := r.load()
		if err == nil && s.PriceAutoSync {
			if err := r.paths.check(r.base.PricingPaths.ModelsDev); err != nil {
				r.logger.Logger.Warn("跳过价格自动同步", "error", err)
				if !sleepContext(r.ctx, time.Hour) {
					return
				}
				continue
			}
			snapshot, err := modelsdev.LoadSnapshot(r.base.PricingPaths.ModelsDev)
			var stamp time.Time
			if err == nil && snapshot != nil {
				stamp, _ = time.Parse(time.RFC3339Nano, snapshot.SyncedAt)
			}
			if stamp.IsZero() || time.Since(stamp) >= 24*time.Hour {
				<-r.business.Resources.SyncPricing()
			}
		}
		if !sleepContext(r.ctx, time.Hour) {
			return
		}
	}
}

func (r *businessRuntime) clockLoop() {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-r.ctx.Done():
			return
		case <-ticker.C:
		case <-r.clockWake:
		}
		o := r.clockOpts.Load()
		if o != nil && clockMoved(*o, r.business.Dashboard.Snapshot().Query, time.Now()) {
			r.business.Dashboard.NotifyClockAdvanced()
		}
	}
}

func clockMoved(o report.SummaryOptions, h query.QueryHandle, now time.Time) bool {
	if h.AsOf == "" {
		return false
	}
	r := o.Range
	if r.RollingHours != nil {
		return true
	}
	if r.Days == nil && r.StartAt == nil && r.From == nil {
		return false
	}
	loc, _, err := timeutil.ResolveTZ(o.Timezone)
	if err != nil {
		return false
	}
	stamp, err := time.Parse(time.RFC3339Nano, h.AsOf)
	if err != nil {
		return false
	}
	day := now.In(loc).Format(time.DateOnly)
	if day == stamp.In(loc).Format(time.DateOnly) {
		return false
	}
	if r.Days != nil || r.UntilNow {
		return true
	}
	if r.From != nil && r.To != nil {
		return *r.From <= day && day <= *r.To
	}
	return r.StartAt != nil && r.EndAt != nil && len(*r.StartAt) >= 10 && len(*r.EndAt) >= 10 &&
		(*r.StartAt)[:10] <= day && day <= (*r.EndAt)[:10]
}
