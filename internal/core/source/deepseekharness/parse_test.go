package deepseekharness

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/source"
	"github.com/ywltby/tokenscope/internal/testutil"
)

const (
	header4 = `{"type":"session","id":"s","version":4,"isSeeded":false}`
	header0 = `{"type":"session","id":"s","version":0}`
	message = `{"type":"assistant/message","time":1234,"seq":%d,"data":{"turn":1,"step":1,"usage":{"inputTokens":%d,"outputTokens":0}}}`
	attempt = `{"type":"assistant/attempt","time":1200,"seq":0,"data":{"turn":1,"step":1,"stream":[{"type":"chunk","chunk":{"type":"usage","usage":{"inputTokens":%d,"outputTokens":0}}}]}}`
	chunk   = `{"type":"assistant/chunk","time":1200,"seq":%d,"data":{"turn":1,"step":1,"chunk":{"type":"usage","usage":{"inputTokens":24,"outputTokens":1}}}}`
	marker  = `{"type":"session/end-seed","seq":%d,"time":1,"data":{"inherited":true}}`
	retry   = `{"type":"llm/retry-started","seq":%d,"time":1,"data":{"turn":1,"step":1}}`
)

func lines(rows ...string) string { return strings.Join(rows, "\n") + "\n" }
func parseBytes(t *testing.T, raw []byte, compressed bool, wantErr bool) source.FileParse {
	t.Helper()
	name := "session.v4.jsonl"
	if compressed {
		name += ".zstd"
	}
	path := filepath.Join(testutil.RecycledTempDir(t), name)
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	p, err := Parse(f, path)
	if (err != nil) != wantErr || wantErr && (p.Stats.IOErrors != 1 || len(p.Events)+len(p.DSHZeros) > 0) {
		t.Fatalf("want error %t, got %+v %v", wantErr, p, err)
	}
	return p
}
func parseRows(t *testing.T, rows ...string) source.FileParse {
	t.Helper()
	return parseBytes(t, []byte(lines(rows...)), false, false)
}
func encode(t *testing.T, pieces ...string) []byte {
	t.Helper()
	enc, err := zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1))
	if err != nil {
		t.Fatal(err)
	}
	defer enc.Close()
	var buf []byte
	for _, s := range pieces {
		buf = enc.EncodeAll([]byte(s), buf)
	}
	return buf
}

func TestHeaderEffortTracksRetryForkAndCompaction(t *testing.T) {
	const header = `{"type":"request/header","seq":%d,"data":{"header":{"config":{"model":"raw"%s}}}}`
	rows := []string{header4, fmt.Sprintf(header, 0, `,"reasoningEffort":"high"`), fmt.Sprintf(message, 1, 10),
		fmt.Sprintf(retry, 2), fmt.Sprintf(header, 3, `,"reasoningEffort":"max"`),
		`{"type":"request/context","seq":4,"data":{"model":"raw"}}`, fmt.Sprintf(message, 5, 15),
		`{"type":"compaction/summary","seq":6,"time":1234,"data":{"compactionId":"c","usage":{"inputTokens":2,"outputTokens":1}}}`,
		fmt.Sprintf(retry, 7), fmt.Sprintf(header, 8, ""), fmt.Sprintf(message, 9, 20),
		fmt.Sprintf(retry, 10), fmt.Sprintf(header, 11, `,"reasoningEffort":7`), fmt.Sprintf(message, 12, 25)}
	for _, p := range []source.FileParse{parseRows(t, rows...), parseBytes(t, encode(t, lines(rows...)), true, false)} {
		want := []string{"high", "max", "", "", ""}
		if len(p.Events) != len(want) || p.Stats.BadLines != 0 {
			t.Fatalf("%+v", p)
		}
		for i, e := range p.Events {
			if e.RequestSettings != (model.RequestSettings{ReasoningEffort: want[i]}) || e.Model != "raw" {
				t.Errorf("request %d: %+v", i, e)
			}
		}
	}
	fork := parseRows(t, strings.Replace(header4, "false", "true", 1), fmt.Sprintf(header, 0, `,"reasoningEffort":"high"`), fmt.Sprintf(marker, 1), fmt.Sprintf(message, 2, 13))
	if len(fork.Events) != 1 || fork.Events[0].RequestSettings.ReasoningEffort != "" {
		t.Fatalf("inherited settings %+v", fork)
	}
	old := parseRows(t, header0, fmt.Sprintf(header, 0, `,"reasoningEffort":"low"`), fmt.Sprintf(chunk, 1), fmt.Sprintf(header, 2, `,"reasoningEffort":"high"`))
	if len(old.Events) != 1 || old.Events[0].RequestSettings.ReasoningEffort != "low" {
		t.Fatalf("legacy chunk %+v", old)
	}
}

func TestFrameBoundariesAndUsage(t *testing.T) {
	src, err := os.ReadFile(filepath.Join(testutil.CheckoutRoot(t), "testdata", "fixtures", "deepseekharness", "session.v4.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	i := bytes.IndexByte(src, '\n') + 1
	frames := encode(t, string(src[:i]))
	frames = append(frames, 0x50, 0x2a, 0x4d, 0x18, 1, 0, 0, 0, 42)
	frames = append(frames, encode(t, string(src[i:]))...)
	p := parseBytes(t, frames, true, false)
	if len(p.Events) != 3 || p.Stats.BadLines != 0 || p.PendingTail {
		t.Fatalf("%+v", p)
	}
	a, b, c := p.Events[0], p.Events[1], p.Events[2]
	if a.InputTokens != 12 || a.CacheReadTokens != 20 || a.CacheWriteTokens != 3 || a.Model != "provider/model" || a.TS.UnixMilli() != 1002 || a.Project == model.UnknownProject || b.OutputTokens != 2 || b.Model != "default" || c.InputTokens != 5 || c.DSHAttempt {
		t.Fatalf("%+v", p.Events)
	}
	last := encode(t, strings.Replace(fmt.Sprintf(message, 4, 91), "\"step\":1", "\"step\":4", 1)+"\n")
	torn := append(frames, last[:len(last)-1]...)
	p = parseBytes(t, torn, true, false)
	if !p.PendingTail || len(p.Events) != 3 {
		t.Fatalf("torn: %+v", p)
	}
	full := append(torn, last[len(last)-1])
	if p = parseBytes(t, full, true, false); p.PendingTail || len(p.Events) != 4 {
		t.Fatalf("repaired: %+v", p)
	}
	full[len(full)-1] ^= 1
	parseBytes(t, full, true, true)
	parseBytes(t, append(frames, 1, 2, 3, 4), true, true)
}

func TestReplaceRetryAndDamage(t *testing.T) {
	for _, n := range []int{0, 60, 150} {
		p := parseRows(t, header4, fmt.Sprintf(attempt, n), fmt.Sprintf(message, 1, 120))
		if len(p.Events) != 1 || p.Events[0].InputTokens != 120 || p.Events[0].DSHAttempt || p.Events[0].RecordID != `["slot",1,1,0]` || len(p.DSHZeros) != 0 {
			t.Fatalf("%+v", p)
		}
		p = parseRows(t, header4, fmt.Sprintf(attempt, n), fmt.Sprintf(message, 1, -1), fmt.Sprintf(retry, 2), fmt.Sprintf(message, 3, 30))
		if len(p.Events) != 1 || len(p.DSHZeros) != 0 || p.Events[0].InputTokens != 30 || p.Events[0].RecordID != `["slot",1,1,1]` || p.Stats.BadLines != 1 || !p.DSHDamaged || p.PendingTail {
			t.Fatalf("bad sample: %+v", p)
		}
	}
	p := parseRows(t, header4, fmt.Sprintf(attempt, 100), fmt.Sprintf(retry, 1), fmt.Sprintf(message, 2, 120))
	if len(p.Events) != 2 || !p.Events[0].DSHAttempt || p.Events[1].DSHAttempt {
		t.Fatalf("retry: %+v", p)
	}
	p = parseRows(t, header4, fmt.Sprintf(attempt, 100), fmt.Sprintf(message, 1, 0))
	if len(p.DSHZeros) != 1 || len(p.Events) != 0 || p.DSHZeros[0].DSHAttempt {
		t.Fatalf("zero: %+v", p)
	}
	for _, bad := range []string{"{bad", fmt.Sprintf(retry, 2), `{"type":"llm/retry-started","seq":1,"data":{}}`} {
		p = parseRows(t, header4, fmt.Sprintf(attempt, 100), bad, fmt.Sprintf(message, 2, 0))
		if !p.PendingTail || p.Stats.BadLines == 0 || len(p.DSHZeros) != 0 || len(p.Events) > 0 && !p.Events[0].DSHAddOnly {
			t.Fatalf("bad boundary: %+v", p)
		}
	}
}

func TestSeededForkNeedsFinalCut(t *testing.T) {
	seeded := strings.Replace(header4, "false", "true", 1)
	head := lines(seeded, fmt.Sprintf(marker, 0), fmt.Sprintf(message, 1, 80), `{"type":"request/context","seq":2,"data":{"model":"active"}}`)
	tail := lines(fmt.Sprintf(marker, 3), fmt.Sprintf(attemptWithSeq(), 40), `{"type":"session/end-seed","seq":5,"data":{}}`)
	for _, z := range []bool{true, false} {
		half := []byte(head + fmt.Sprintf(marker, 3))
		full := []byte(head + tail)
		if z {
			full = encode(t, head, tail)
			half = full[:len(full)-1]
		}
		p := parseBytes(t, half, z, false)
		if !p.PendingTail || len(p.Events)+len(p.DSHZeros) > 0 {
			t.Fatalf("partial cut: %+v", p)
		}
		p = parseBytes(t, full, z, false)
		if p.PendingTail || len(p.Events) != 1 || p.Events[0].InputTokens != 40 || p.Events[0].Model != "active" {
			t.Fatalf("wrong cut: %+v", p)
		}
	}
	p := parseBytes(t, []byte(head+"{bad\n"), false, false)
	if !p.PendingTail || len(p.Events)+len(p.DSHZeros) != 0 {
		t.Fatalf("damaged marker: %+v", p)
	}
	parseBytes(t, []byte(lines(seeded, fmt.Sprintf(message, 0, 80))), false, true)
	parseBytes(t, []byte(lines(header4, fmt.Sprintf(marker, 0))), false, true)
}
func attemptWithSeq() string { return strings.Replace(attempt, `"seq":0`, `"seq":4`, 1) }

func TestLegacyRangesPackedRunsAndBoundaries(t *testing.T) {
	const packed = `{"type":"text-chunks","seq0":0,"time0":1,"data":{"texts":["a","b"],"dt":[1],"index":0,"turn":1,"step":1}}`
	const oldMsg = `{"type":"assistant/message","seq":6,"time":1235,"sourceEventSeqs":%s,"data":{"turn":1,"step":1,"provenance":{"model":"legacy"}}}`
	for _, tc := range []struct {
		refs   string
		chunks []int
		bad    bool
	}{
		{"[2,5]", []int{2, 5}, false}, {"[[2,5]]", []int{2, 3, 4, 5}, false}, {"[1,[3,5]]", []int{1, 3, 4, 5}, false},
		{"[[5,2]]", []int{2, 5}, true}, {"[[1,9007199254740991]]", []int{2, 5}, true}, {"[1,[1,3]]", []int{2, 5}, true},
	} {
		rows := []string{header0}
		for i := range 6 {
			r := fmt.Sprintf(`{"type":"tool/result","seq":%d,"data":{}}`, i)
			for _, j := range tc.chunks {
				if i == j {
					r = fmt.Sprintf(chunk, i)
				}
			}
			rows = append(rows, r)
		}
		p := parseRows(t, append(rows, fmt.Sprintf(oldMsg, tc.refs))...)
		if tc.bad {
			if !p.PendingTail || p.Stats.BadLines != 1 || len(p.Events) != 0 {
				t.Fatalf("unsafe range %s: %+v", tc.refs, p)
			}
		} else if p.PendingTail || len(p.Events) != 1 || p.Events[0].DSHAttempt || p.Events[0].InputTokens != 24 || p.Events[0].Model != "legacy" {
			t.Fatalf("%s: %+v", tc.refs, p)
		}
	}
	for _, closeType := range []string{"turn/end", "step/end", "llm/retry", "llm/retry-started"} {
		p := parseRows(t, `{"type":"session","version":1,"id":"s","seedLength":3}`, packed, fmt.Sprintf(message, 2, 88), fmt.Sprintf(chunk, 3), fmt.Sprintf(`{"type":"%s","seq":4,"data":{"turn":1,"step":1}}`, closeType))
		if len(p.Events) != 1 || p.Events[0].InputTokens != 24 || !p.Events[0].DSHAttempt || p.Stats.BadLines != 0 {
			t.Fatalf("%s: %+v", closeType, p)
		}
	}
}
func TestDamagedBoundaryOnlyAllowsClosedPositiveSlots(t *testing.T) {
	p := parseRows(t, header4, fmt.Sprintf(attempt, 100), "{broken")
	if !p.PendingTail || len(p.Events) != 0 {
		t.Fatalf("unclosed attempt: %+v", p)
	}
	p = parseRows(t, header4, fmt.Sprintf(attempt, 100), fmt.Sprintf(retry, 1), fmt.Sprintf(message, 2, 0), "{broken")
	if !p.PendingTail || len(p.Events) != 1 || !p.Events[0].DSHAddOnly || len(p.DSHZeros) != 0 {
		t.Fatalf("closed attempt: %+v", p)
	}
}

func TestInvalidTerminalDoesNotFallBack(t *testing.T) {
	for _, usage := range []string{"null", `{"inputTokens":0,"outputTokens":-1}`, `{"inputTokens":2.5,"outputTokens":0}`, `{"inputTokens":18446744073709551615,"outputTokens":1}`, `{"inputTokens":0,"outputTokens":0,"reasoningTokens":"x"}`} {
		row := fmt.Sprintf(`{"type":"assistant/message","seq":1,"time":3,"data":{"turn":1,"step":1,"usage":%s,"stream":[{"type":"chunk","chunk":{"type":"usage","usage":{"inputTokens":5,"outputTokens":5}}}]}}`, usage)
		p := parseRows(t, header4, fmt.Sprintf(attempt, 0), row)
		if !p.DSHDamaged || p.PendingTail || len(p.Events)+len(p.DSHZeros) != 0 || p.Stats.BadLines != 1 {
			t.Fatalf("%s: %+v", usage, p)
		}
	}
	p := parseRows(t, header4, fmt.Sprintf(attempt, -1), fmt.Sprintf(message, 1, 42))
	if p.DSHDamaged || p.PendingTail || len(p.Events) != 1 || p.Events[0].InputTokens != 42 || p.Stats.BadLines != 1 {
		t.Fatalf("later valid sample: %+v", p)
	}
}

func TestCompactionIdentity(t *testing.T) {
	summary := `{"type":"compact/summary","seq":1,"time":5,"data":{"usage":{"inputTokens":4,"outputTokens":5}}}`
	for data, id := range map[string]string{`{"compactionId":"real"}`: "real", "{}": "legacy-compaction:s:0"} {
		p := parseRows(t, header0, fmt.Sprintf(`{"type":"compact/start","seq":0,"data":%s}`, data), summary)
		if len(p.Events) != 1 || p.Events[0].RecordID != fmt.Sprintf(`["compact","%s"]`, id) || p.Events[0].Project != model.UnknownProject || p.Events[0].Model != model.UnknownModel {
			t.Fatalf("%+v", p)
		}
	}
	p := parseRows(t, header0, strings.Replace(summary, `"seq":1`, `"seq":0`, 1))
	if !p.PendingTail || p.Stats.BadLines != 1 || len(p.Events) != 0 {
		t.Fatalf("no start: %+v", p)
	}
}
