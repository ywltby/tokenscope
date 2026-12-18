package report

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/collectionstatus"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/settings"
	"github.com/ywltby/tokenscope/internal/core/source/discovery"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestDeepSeekDiagnostics(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	d := discovery.ContextForHome(root, discovery.StartupEnv{DSHHome: "relative"})
	base := d.DefaultRoots[model.DeepSeekHarness][0]
	if err := os.MkdirAll(filepath.Join(base, ".segments"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, ".segments", "sessions.sqlite"), []byte("never parse"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, hasFile := range []bool{false, true} {
		if hasFile {
			dir := filepath.Join(base, "p", "s")
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "session.v4.jsonl"), nil, 0600); err != nil {
				t.Fatal(err)
			}
		}
		rows, err := SourceStatuses(t.Context(), SummaryOptions{DataDir: filepath.Join(root, "data"), Discovery: &d, Settings: settings.Default()})
		if err != nil {
			t.Fatal(err)
		}
		row := statusFind(t, rows, model.DeepSeekHarness)
		if len(row.Diagnostics) != 2 || row.Diagnostics[0].Kind != "deepseek_harness_sqlite_unsupported" || row.Diagnostics[1].Path != "DSH_HOME" || (row.Files > 0) != hasFile {
			t.Fatalf("status: %+v", row)
		}
	}
}

func TestDeepSeekBatchKeepsPositiveLoser(t *testing.T) {
	a := model.UsageEvent{Agent: model.DeepSeekHarness, TS: time.UnixMilli(2), SessionID: "s", Model: "m", RecordID: `["slot",1,2,0]`, SourcePath: "a", InputTokens: 80}
	b := a
	b.SourcePath = "b"
	b.TS = time.UnixMilli(3)
	b.InputTokens = 0
	batch := buildNativeBatch([]model.UsageEvent{b, a})
	if len(batch.Writes) != 1 || batch.Writes[0].Tokens.Input != 80 || len(batch.Dropped) != 1 || len(batch.Retractions) != 1 || batch.Retractions[0].SourceFile != "b" {
		t.Fatalf("lost positive observation: %+v", batch)
	}
}

func TestDeepSeekPersistentReplay(t *testing.T) {
	const head = `{"type":"session","id":"s","version":4,"isSeeded":false}` + "\n"
	const attempt = `{"type":"assistant/attempt","time":1,"seq":0,"data":{"turn":1,"step":1,"stream":[{"type":"chunk","chunk":{"type":"usage","usage":{"inputTokens":0,"outputTokens":0}}}]}}` + "\n"
	const msg = `{"type":"assistant/message","seq":%d,"time":%d,"data":{"turn":1,"step":1,"usage":{"inputTokens":%d,"outputTokens":0}}}` + "\n"
	for _, scenario := range []string{"cached", "disabled", "missing", "damaged", "retry", "boundary", "seeded", "torn"} {
		t.Run(scenario, func(t *testing.T) {
			root := testutil.RecycledTempDir(t)
			a, b := filepath.Join(root, "a"), filepath.Join(root, "b")
			opts := SummaryOptions{
				DataDir: filepath.Join(root, "state"), By: aggregate.ByDay, Settings: settings.Default(),
				SourcePlans: []SourcePlan{
					{Agent: model.DeepSeekHarness, Root: a},
					{Agent: model.DeepSeekHarness, Root: b},
				},
			}
			write := func(dir, body string) {
				t.Helper()
				path := filepath.Join(dir, "p", "s", "session.v4.jsonl")
				if scenario == "torn" {
					path += ".zstd"
				}
				if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(body), 0600); err != nil {
					t.Fatal(err)
				}
			}
			check := func(want string, requests uint64) {
				t.Helper()
				s := NewService(ServiceConfig{Tracker: collectionstatus.New()})
				defer s.Close()
				r, err := s.Summary(t.Context(), opts)
				if err != nil {
					t.Fatal(err)
				}
				if r.Totals.Requests != requests || r.Totals.Tokens.Total().String() != want {
					t.Fatalf("expected %s / %d: %+v %+v %+v", want, requests, r.Totals, r.Sources, r.Warnings)
				}
			}
			const retry = `{"type":"llm/retry-started","seq":%d,"time":3,"data":{"turn":1,"step":1}}` + "\n"
			switch scenario {
			case "retry":
				write(a, head+attempt+fmt.Sprintf(msg, 1, 2, 120))
				check("120", 1)
				second := fmt.Sprintf(retry, 2) + fmt.Sprintf(msg, 3, 4, 30)
				write(a, head+attempt+fmt.Sprintf(msg, 1, 2, -1)+second)
				check("150", 2)
				write(a, head+attempt+fmt.Sprintf(msg, 1, 2, 90)+second)
				check("120", 2)
			case "boundary":
				prefix := head + strings.Replace(attempt, `"inputTokens":0`, `"inputTokens":100`, 1)
				write(a, prefix)
				check("100", 1)
				write(a, prefix+"{bad\n"+fmt.Sprintf(msg, 2, 4, 0))
				check("100", 1)
				write(a, prefix+fmt.Sprintf(retry, 1)+fmt.Sprintf(msg, 2, 4, 0))
				check("100", 1)
			case "torn":
				enc, err := zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1))
				if err != nil {
					t.Fatal(err)
				}
				defer enc.Close()
				first := enc.EncodeAll([]byte(head+fmt.Sprintf(msg, 0, 1, 80)), nil)
				frames := enc.EncodeAll([]byte(fmt.Sprintf(retry, 1)+fmt.Sprintf(msg, 2, 4, 30)), first)
				write(a, string(frames[:len(frames)-1]))
				check("80", 1)
				write(a, string(frames))
				check("110", 2)
				check("110", 2)
			case "damaged":
				for _, n := range []int{120, -1, 90} {
					write(a, head+attempt+fmt.Sprintf(msg, 1, 2, n))
					if n < 0 {
						n = 120
					}
					check(fmt.Sprint(n), 1)
				}
			case "seeded":
				const prefix = `{"type":"session","id":"c","version":4,"isSeeded":true}
{"type":"session/end-seed","seq":0,"time":0,"data":{"inherited":true}}
`
				tail := prefix + fmt.Sprintf(msg, 1, 2, 80) + `{"type":"session/end-seed","seq":2,"time":3,"data":`
				write(a, tail)
				check("0", 0)
				write(a, tail+"{\"inherited\":true}}\n"+fmt.Sprintf(msg, 3, 4, 10))
				check("10", 1)
			default:
				write(a, head+fmt.Sprintf(msg, 0, 2, 80))
				check("80", 1)
				write(b, head+fmt.Sprintf(msg, 0, 3, 0))
				check("0", 0)
				switch scenario {
				case "disabled":
					opts.SourcePlans = opts.SourcePlans[1:]
				case "missing":
					// Hide the synthetic file from discovery without deleting it.
					path := filepath.Join(a, "p", "s", "session.v4.jsonl")
					if err := os.Rename(path, path+".offline"); err != nil {
						t.Fatal(err)
					}
				}
				write(b, head+fmt.Sprintf(msg, 0, 1, 60))
				check("80", 1)
				opts.Refresh = true
				check("80", 1)
			}
		})
	}
}
