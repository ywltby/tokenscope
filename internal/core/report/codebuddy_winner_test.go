package report

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/ywltby/tokenscope/internal/core/decimal"
	"github.com/ywltby/tokenscope/internal/core/history"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/pricing"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestCodeBuddyWinnerAndCostAreIndependentOfScanPartition(t *testing.T) {
	now := time.UnixMilli(1791900000123).UTC()
	source, want := [3]model.UsageEvent{}, model.TokenCounts{Input: 7, Output: 3}
	for i, input := range []uint64{1, 4, 7} {
		source[i] = model.UsageEvent{
			Agent: model.CodeBuddyCLI, TS: now, Model: "sample-model",
			SessionID: "sample-session", RecordID: "[\"step\",\"sample-message\",1]",
			SourcePath: []string{"a.jsonl", "b.jsonl", "c.jsonl"}[i], Line: 1,
			InputTokens: input, OutputTokens: 10 - input,
		}
	}
	prices := pricing.New()
	prices.AddEntry(pricing.Entry{Display: "sample-model", Plan: pricing.PricePlan{Base: pricing.PriceRates{
		Input: pricing.FixedRate(decimal.FromUint64(1)), Output: pricing.FixedRate(decimal.FromUint64(2)),
	}}})

	for _, tc := range []struct {
		name   string
		rounds [][]model.UsageEvent
	}{
		{"cold", [][]model.UsageEvent{{source[1], source[2], source[0]}}},
		{"cold_reverse", [][]model.UsageEvent{{source[0], source[2], source[1]}}},
		{"low_high_middle", [][]model.UsageEvent{{source[0]}, {source[2]}, {source[1]}}},
		{"low_middle_high", [][]model.UsageEvent{{source[0]}, {source[1]}, {source[2]}}},
		{"middle_low_high", [][]model.UsageEvent{{source[1]}, {source[0]}, {source[2]}}},
		{"middle_high_low", [][]model.UsageEvent{{source[1]}, {source[2]}, {source[0]}}},
		{"high_low_middle", [][]model.UsageEvent{{source[2]}, {source[0]}, {source[1]}}},
		{"high_middle_low", [][]model.UsageEvent{{source[2]}, {source[1]}, {source[0]}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			path := filepath.Join(testutil.RecycledTempDir(t), "history.db")
			var first history.Row
			for i, round := range tc.rounds {
				func() {
					db, err := history.Open(ctx, path)
					if err != nil {
						t.Fatal(err)
					}
					defer func() {
						if err := db.Close(); err != nil {
							t.Error(err)
						}
					}()
					if _, err := db.WriteCollected(ctx, buildNativeBatch(round).Writes, nil); err != nil {
						t.Fatal(err)
					}
					snapshot, err := db.ReadSnapshot(ctx)
					if err != nil {
						t.Fatal(err)
					}
					defer snapshot.Close()
					var rows []history.Row
					err = snapshot.ForEachRowBatchWindow(ctx, history.RowWindow{}, 8, func(batch []history.Row) error {
						rows = append(rows, batch...)
						return nil
					})
					if err != nil || len(rows) != 1 {
						t.Fatalf("expected one durable request, got %d rows and error %v", len(rows), err)
					}
					row := rows[0]
					if i == 0 {
						first = row
					} else if row.ID != first.ID || row.EventKey != first.EventKey {
						t.Fatalf("stable event identity changed from %d/%q to %d/%q", first.ID, first.EventKey, row.ID, row.EventKey)
					}
					if i+1 != len(tc.rounds) {
						return
					}
					tokens, err := row.TokensParsed()
					if err != nil || tokens != want {
						t.Errorf("winning buckets = %+v, error %v; want %+v", tokens, err, want)
					}
					if got := prices.EstimateForAgent(model.CodeBuddyCLI, row.ModelRaw, tokens, now); got == nil || got.Cost.String() != "0.000013" {
						t.Errorf("estimated cost = %+v; want 0.000013 USD", got)
					}
				}()
			}
		})
	}
}

func TestCodeBuddyNativeBatchKeepsDistinctObservations(t *testing.T) {
	a := model.UsageEvent{
		Agent: model.CodeBuddyCLI, TS: time.Unix(100, 0), SessionID: "s", RecordID: "[\"step\",\"m\",1]",
		Model: "raw-model", SourcePath: "a", Project: "C:/work/old", InputTokens: 4, OutputTokens: 6,
	}
	b := a
	b.SourcePath, b.InputTokens, b.OutputTokens = "z", 7, 3
	cwd := "C:/work/alternate"
	bContext := b
	bContext.Project, bContext.SessionInitialCWD, bContext.EventCWD = cwd, &cwd, &cwd
	cwdAgain := cwd
	bReplay := bContext
	bReplay.SessionInitialCWD, bReplay.EventCWD = &cwdAgain, &cwdAgain
	batch := buildNativeBatch([]model.UsageEvent{a, b, a, bContext, bReplay})
	if len(batch.Writes) != 1 || len(batch.Dropped) != 1 || batch.Dropped[0].Count != 4 {
		t.Fatalf("one representative and four dropped rows expected: %+v", batch)
	}
	write := batch.Writes[0]
	if write.EventKey != b.NativeSourceKey() || len(write.CodeBuddyObservations) != 2 {
		t.Fatalf("representative lost distinct proof candidates or kept a duplicate: %+v", write)
	}
	other, proof := write.CodeBuddyObservations[0], write.CodeBuddyObservations[1]
	if other.EventKey != a.NativeSourceKey() || other.Tokens != a.TokenCounts() ||
		proof.EventKey != b.NativeSourceKey() || proof.Tokens != b.TokenCounts() ||
		proof.ProjectKey == nil || *proof.ProjectKey != cwd || proof.EventCWD == nil || *proof.EventCWD != cwd {
		t.Errorf("alternate proof lost usage or directories: %+v / %+v", other, proof)
	}
}
