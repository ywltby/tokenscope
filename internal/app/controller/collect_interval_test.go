package controller

import (
	"errors"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/ywltby/tokenscope/internal/core/settings"
)

func intervalSettings(seconds uint32) settings.Settings {
	s := settings.Default()
	s.CollectIntervalSecs = &seconds
	return s
}

func intervalController(t *testing.T) (*SettingsController, *settingsStoreProbe, chan struct{}) {
	t.Helper()
	p := newSettingsStoreProbe(t)
	p.value = intervalSettings(10)
	changes := make(chan struct{}, 128)
	c := NewSettingsController(SettingsDeps{Load: p.load, Save: p.save, Invalidate: func() { changes <- struct{}{} }})
	settleSettings(t, c, p, p.value, nil)
	return c, p, changes
}

func intervalState(t *testing.T, c *SettingsController, value uint32, err error) {
	t.Helper()
	got := c.Snapshot().CollectInterval
	if got.Value != value || !got.Known || got.Saving || !errors.Is(got.Err, err) {
		t.Fatalf("interval = %+v; want settled %d, error %v", got, value, err)
	}
}

func flushIntervalChanges(changes chan struct{}) {
	for {
		select {
		case <-changes:
		default:
			return
		}
	}
}

func finishIntervalRead(t *testing.T, changes chan struct{}, reply chan settingsReadResult, result settingsReadResult) {
	t.Helper()
	flushIntervalChanges(changes)
	reply <- result
	settingsReceive(t, changes)
}

func TestCollectIntervalRefreshAfterSaveUpdatesRollback(t *testing.T) {
	c, p, _ := intervalController(t)
	done := c.SetCollectInterval(30)
	settingsReceive(t, p.writes).complete <- nil
	settingsReceive(t, done)
	settleSettings(t, c, p, intervalSettings(60), nil)
	intervalState(t, c, 60, nil)
	want := errors.New("synthetic interval write failure")
	done = c.SetCollectInterval(5)
	settingsReceive(t, p.writes).complete <- want
	settingsReceive(t, done)
	intervalState(t, c, 60, want)
}

func TestCollectIntervalRejectsOnlyReadsOverlappingWrite(t *testing.T) {
	for _, writeFirst := range []bool{false, true} {
		for _, readFirst := range []bool{false, true} {
			t.Run(fmt.Sprintf("write-starts-first=%v/read-finishes-first=%v", writeFirst, readFirst), func(t *testing.T) {
				c, p, _ := intervalController(t)
				var done <-chan struct{}
				var write settingsTestWrite
				if writeFirst {
					done = c.SetCollectInterval(30)
					write = settingsReceive(t, p.writes)
				}
				refresh := c.Refresh()
				stale := settingsReceive(t, p.reads)
				if !writeFirst {
					done = c.SetCollectInterval(30)
					write = settingsReceive(t, p.writes)
				}
				if readFirst {
					stale <- settingsReadResult{value: intervalSettings(60)}
					settingsReceive(t, refresh)
					if got := c.Snapshot().CollectInterval; got.Value != 30 || !got.Saving {
						t.Fatalf("read replaced in-flight selection: %+v", got)
					}
				}
				write.complete <- nil
				settingsReceive(t, done)
				if !readFirst {
					stale <- settingsReadResult{value: intervalSettings(60)}
					settingsReceive(t, refresh)
				}
				intervalState(t, c, 30, nil)
				settleSettings(t, c, p, intervalSettings(5), nil)
				intervalState(t, c, 5, nil)
			})
		}
	}
}

func TestCollectIntervalFailedOverlappingWriteRecoversLatestValue(t *testing.T) {
	for _, writeFirst := range []bool{false, true} {
		for _, readFirst := range []bool{false, true} {
			t.Run(fmt.Sprintf("write-starts-first=%v/read-finishes-first=%v", writeFirst, readFirst), func(t *testing.T) {
				c, p, changes := intervalController(t)
				var done <-chan struct{}
				var write settingsTestWrite
				if writeFirst {
					done = c.SetCollectInterval(30)
					write = settingsReceive(t, p.writes)
				}
				refresh := c.Refresh()
				stale := settingsReceive(t, p.reads)
				if !writeFirst {
					done = c.SetCollectInterval(30)
					write = settingsReceive(t, p.writes)
				}
				if readFirst {
					stale <- settingsReadResult{value: intervalSettings(60)}
					settingsReceive(t, refresh)
				}
				want := errors.New("synthetic interval write failure")
				write.complete <- want
				settingsReceive(t, done)
				recovery := settingsReceive(t, p.reads)
				if c.SetCollectInterval(10) != nil {
					t.Fatal("idle reselection invalidated failure recovery")
				}
				intervalState(t, c, 10, want)
				recovered := intervalSettings(60)
				quit := "quit"
				recovered.CloseAction, recovered.PriceAutoSync = &quit, false
				finishIntervalRead(t, changes, recovery, settingsReadResult{value: recovered})
				intervalState(t, c, 60, want)
				if got := c.Snapshot(); got.CloseAction.Value != CloseAsk || !got.PriceAutoSync.Value {
					t.Fatalf("interval recovery changed unrelated settings: %+v", got)
				}
				if !readFirst {
					stale <- settingsReadResult{value: intervalSettings(300)}
					settingsReceive(t, refresh)
					intervalState(t, c, 60, want)
				}
				// Recovery supplies the rollback baseline for the next failed save.
				done = c.SetCollectInterval(5)
				settingsReceive(t, p.writes).complete <- want
				settingsReceive(t, done)
				intervalState(t, c, 60, want)
			})
		}
	}
}

func TestCollectIntervalFailureStillWritesLatestChoiceEqualToOldBaseline(t *testing.T) {
	for _, finalSucceeds := range []bool{false, true} {
		t.Run(fmt.Sprint(finalSucceeds), func(t *testing.T) {
			c, p, changes := intervalController(t)
			refresh := c.Refresh()
			stale := settingsReceive(t, p.reads)
			done := c.SetCollectInterval(30)
			first := settingsReceive(t, p.writes)
			c.SetCollectInterval(5)
			if c.SetCollectInterval(10) != done {
				t.Fatal("latest selection did not join the serial write queue")
			}
			first.complete <- errors.New("first interval write failed")
			last := settingsReceive(t, p.writes)
			if last.next.CollectIntervalSecs == nil || *last.next.CollectIntervalSecs != 10 {
				t.Fatalf("last choice was skipped or intermediate choice written: %+v", last.next)
			}
			var want error
			if !finalSucceeds {
				want = errors.New("final interval write failed")
			}
			last.complete <- want
			settingsReceive(t, done)
			if !finalSucceeds {
				finishIntervalRead(t, changes, settingsReceive(t, p.reads), settingsReadResult{value: intervalSettings(60)})
				intervalState(t, c, 60, want)
			} else {
				intervalState(t, c, 10, nil)
			}
			stale <- settingsReadResult{value: intervalSettings(300)}
			settingsReceive(t, refresh)
			if finalSucceeds {
				intervalState(t, c, 10, nil)
			} else {
				intervalState(t, c, 60, want)
			}
		})
	}
}

func TestCollectIntervalReadAtFailedQueueBoundarySavesLatestChoice(t *testing.T) {
	c, p, _ := intervalController(t)
	want := errors.New("first interval write failed")
	var started atomic.Bool
	refreshes := make(chan (<-chan struct{}), 1)
	c.deps.Invalidate = func() {
		state := c.Snapshot().CollectInterval
		// Start the read at the observable boundary between the failed
		// attempt and the queued equal-baseline decision. The callback
		// remains nonblocking, including its nested Refresh invalidation.
		if state.Saving && errors.Is(state.Err, want) && started.CompareAndSwap(false, true) {
			refreshes <- c.Refresh()
		}
	}
	done := c.SetCollectInterval(30)
	first := settingsReceive(t, p.writes)
	c.SetCollectInterval(10)
	first.complete <- want
	refresh := settingsReceive(t, refreshes)
	read := settingsReceive(t, p.reads)
	last := settingsReceive(t, p.writes)
	if last.next.CollectIntervalSecs == nil || *last.next.CollectIntervalSecs != 10 {
		t.Fatalf("read at the queue boundary did not force the final choice: %+v", last.next)
	}
	last.complete <- nil
	settingsReceive(t, done)
	read <- settingsReadResult{value: intervalSettings(60)}
	settingsReceive(t, refresh)
	intervalState(t, c, 10, nil)
}

func TestCollectIntervalSkippedEqualChoiceAllowsFollowingFreshRead(t *testing.T) {
	c, p, _ := intervalController(t)
	done := c.SetCollectInterval(30)
	first := settingsReceive(t, p.writes)
	c.SetCollectInterval(10)
	first.complete <- errors.New("first interval write failed")
	// No read crossed this queue, so selecting the confirmed baseline
	// needs no second write. A read after completion must still be fresh.
	settingsReceive(t, done)
	intervalState(t, c, 10, nil)
	settleSettings(t, c, p, intervalSettings(60), nil)
	intervalState(t, c, 60, nil)
}

func TestCollectIntervalIdleReselectionPreservesReadAndError(t *testing.T) {
	for _, failed := range []bool{false, true} {
		t.Run(fmt.Sprint(failed), func(t *testing.T) {
			c, p, _ := intervalController(t)
			var want error
			if failed {
				want = errors.New("synthetic interval write failure")
				done := c.SetCollectInterval(30)
				settingsReceive(t, p.writes).complete <- want
				settingsReceive(t, done)
			}
			refresh := c.Refresh()
			read := settingsReceive(t, p.reads)
			if c.SetCollectInterval(10) != nil {
				t.Fatal("idle reselection started a write cycle")
			}
			intervalState(t, c, 10, want)
			read <- settingsReadResult{value: intervalSettings(60)}
			settingsReceive(t, refresh)
			if got := c.Snapshot().CollectInterval; got.Value != 60 || got.Saving {
				t.Fatalf("idle reselection invalidated a fresh read: %+v", got)
			}
		})
	}
}

func TestCollectIntervalLateRecoveryCannotReplaceNewSaveOrRead(t *testing.T) {
	for _, next := range []string{"save", "read"} {
		t.Run(next, func(t *testing.T) {
			c, p, changes := intervalController(t)
			refresh := c.Refresh()
			stale := settingsReceive(t, p.reads)
			done := c.SetCollectInterval(30)
			write := settingsReceive(t, p.writes)
			stale <- settingsReadResult{value: intervalSettings(60)}
			settingsReceive(t, refresh)
			write.complete <- errors.New("synthetic interval write failure")
			settingsReceive(t, done)
			recovery := settingsReceive(t, p.reads)
			if next == "save" {
				done = c.SetCollectInterval(5)
				settingsReceive(t, p.writes).complete <- nil
				settingsReceive(t, done)
			} else {
				settleSettings(t, c, p, intervalSettings(5), nil)
			}
			finishIntervalRead(t, changes, recovery, settingsReadResult{value: intervalSettings(60)})
			intervalState(t, c, 5, nil)
		})
	}
}

func TestCollectIntervalFailedRecoveryKeepsOriginalWriteError(t *testing.T) {
	c, p, changes := intervalController(t)
	refresh := c.Refresh()
	stale := settingsReceive(t, p.reads)
	done := c.SetCollectInterval(30)
	write := settingsReceive(t, p.writes)
	stale <- settingsReadResult{value: intervalSettings(60)}
	settingsReceive(t, refresh)
	want := errors.New("synthetic interval write failure")
	write.complete <- want
	settingsReceive(t, done)
	recovery := settingsReceive(t, p.reads)
	finishIntervalRead(t, changes, recovery, settingsReadResult{err: errors.New("synthetic recovery read failure")})
	intervalState(t, c, 10, want)
	if c.Snapshot().ReadError != nil {
		t.Fatal("interval recovery replaced the original error with a settings-wide read failure")
	}
}
