package query

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"
)

func TestPortSnapshotSharedPricingAndCollectionStillChargeEachSessionInFull(t *testing.T) {
	db := queryTestDB(t)
	ctx := context.Background()
	when := time.Date(2026, 7, 17, 16, 0, 0, 0, time.UTC)
	queryTestWrite(t, db, "shared-1", "one", when)
	queryTestWrite(t, db, "shared-2", "two", when)
	queryTestWrite(t, db, "shared-3", "three", when)
	factory := queryTestPrepare(db, "shared-v1", 1, 8192)
	seed, err := factory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	sharedPrice := seed.Pricing
	if err := seed.Read.Close(); err != nil {
		t.Fatal(err)
	}
	sharedCollection := &struct{ Tag string }{"shared immutable diagnostics"}
	prepare := func(ctx context.Context) (Prepared, error) {
		p, err := factory(ctx)
		p.Pricing, p.Collection = sharedPrice, sharedCollection
		return p, err
	}
	m := NewManager(Config{Random: bytes.NewReader(make([]byte, 16))})
	defer m.Close()
	a, err := m.Begin(ctx, prepare)
	if err != nil {
		t.Fatal(err)
	}
	firstBytes := m.RetainedBytes()
	b, err := m.Begin(ctx, prepare)
	if err != nil || a.QueryID == b.QueryID || firstBytes == 0 || m.RetainedBytes() != 2*firstBytes {
		t.Fatalf("shared snapshot data was not independently charged: A=%+v B=%+v allocation=%d then %d / %v",
			a, b, firstBytes, m.RetainedBytes(), err)
	}
	for _, id := range []string{a.QueryID, b.QueryID} {
		if err := m.WithSnapshot(id, func(s *Snapshot) error {
			if s.Collection() != sharedCollection || s.Pricing() != sharedPrice {
				t.Fatal("fixture did not use exactly the same retained objects")
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	one := 1
	page, err := m.Events(ctx, a.QueryID, EventFilter{Limit: &one})
	if err != nil || len(page.Rows) != 1 || page.Total != 3 {
		t.Fatalf("first shared snapshot paging failed: %+v/%v", page, err)
	}
	if _, err := m.Events(ctx, b.QueryID, EventFilter{Before: &page.Rows[0].Cursor}); !errors.Is(err, ErrQueryExpired) {
		t.Fatalf("shared data improperly permitted cross-session cursor: %v", err)
	}
	if !m.Release(a.QueryID) || m.RetainedBytes() != firstBytes ||
		!m.Release(b.QueryID) || m.RetainedBytes() != 0 {
		t.Fatalf("each independent charge should be released exactly once: %d", m.RetainedBytes())
	}
}

func TestPortSnapshotBeginReapsExpiredAndCapacityEvictsOldest(t *testing.T) {
	db := queryTestDB(t)
	ctx := context.Background()
	now := time.Date(2026, 7, 17, 16, 0, 0, 0, time.UTC)
	queryTestWrite(t, db, "expiry-1", "one", now)
	queryTestWrite(t, db, "expiry-2", "two", now)
	queryTestWrite(t, db, "expiry-3", "three", now)
	m := NewManager(Config{Clock: func() time.Time { return now }})
	defer m.Close()
	prepare := queryTestPrepare(db, "frozen-v1", 1, 0)
	begin := func() QueryHandle {
		t.Helper()
		h, err := m.Begin(ctx, prepare)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	old := begin()
	one := 1
	page, err := m.Events(ctx, old.QueryID, EventFilter{Limit: &one})
	if err != nil || page.Total != 3 || len(page.Rows) != 1 {
		t.Fatalf("old query should be usable before expiry: %+v / %v", page, err)
	}
	now = now.Add(IdleTTL)
	newest := begin()
	if _, err := m.Events(ctx, old.QueryID, EventFilter{Before: &page.Rows[0].Cursor}); !errors.Is(err, ErrQueryExpired) {
		t.Fatalf("Begin did not reap expired old cursor: %v", err)
	}
	m.Release(newest.QueryID)
	oldest := begin()
	for range MaxActiveQueries {
		now = now.Add(time.Second)
		newest = begin()
	}
	if _, err := m.Events(ctx, oldest.QueryID, EventFilter{}); !errors.Is(err, ErrQueryExpired) {
		t.Fatalf("capacity pressure did not expire the oldest session: %v", err)
	}
	if p, err := m.Events(ctx, newest.QueryID, EventFilter{}); err != nil || p.Total != 3 {
		t.Fatalf("capacity eviction harmed the latest snapshot: %+v / %v", p, err)
	}
}
