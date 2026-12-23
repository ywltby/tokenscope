package antigravityide

import (
	"encoding/json"
	"testing"
)

func TestStrictCounters(t *testing.T) {
	for _, s := range []string{`"1.0"`, `"-1"`, `"+1"`, `"18446744073709551616"`, `" 1"`, `""`, `true`, `null`, `1`} {
		var n Counter
		if json.Unmarshal([]byte(s), &n) == nil {
			t.Errorf("accepted %s", s)
		}
	}
	var u Usage
	if json.Unmarshal([]byte(`{"inputTokens":"2","inputTokens":"4"}`), &u) == nil {
		t.Fatal("duplicate key")
	}
	if json.Unmarshal([]byte(`{"inputTokens":"18446744073709551615"}`), &u) != nil || uint64(u.InputTokens) != ^uint64(0) {
		t.Fatal("lost uint64 precision")
	}
}
func TestAttempts(t *testing.T) {
	f := sample(t)
	g := &f.Generators[0]
	g.Usage.ResponseID = ""
	g.RetryInfos = append(g.RetryInfos, g.RetryInfos[0])
	g.Failed = true
	rows, err := Read(t.Context(), "fixture", f)
	if err != nil || len(rows) != 4 || !rows[0].GroupFailed || rows[1].AttemptFailed {
		t.Fatal(rows, err)
	}
	g.RetryInfos[2].Failed = false
	if _, err = Read(t.Context(), "fixture", f); err == nil {
		t.Fatal("duplicate retry changed")
	}
	f = sample(t)
	f.Steps[1].RetryInfos = []Attempt{{Failed: true}, {Usage: &Usage{}}}
	f.Steps[2].Usage = &Usage{}
	rows, err = Read(t.Context(), "fixture", f)
	if err != nil || len(rows) != 3 || rows[2].ID != "C" {
		t.Fatal(rows, err)
	}
}

func TestOutputPartsAndOverflow(t *testing.T) {
	f := sample(t)
	g := &f.Generators[0]
	g.Usage.thinking = true
	g.Usage.ThinkingOutputTokens = 1
	for i := range g.RetryInfos {
		g.RetryInfos[i].Usage.thinking = true
	}
	if _, err := Read(t.Context(), "fixture", f); err == nil {
		t.Fatal("ignored mismatch in thinking tokens")
	}
	g.RetryInfos[0].Usage.ThinkingOutputTokens = 1
	if _, err := Read(t.Context(), "fixture", f); err != nil {
		t.Fatal(err)
	}
	f.Steps[2].Usage.OutputTokens = ^Counter(0)
	if _, err := Read(t.Context(), "fixture", f); err == nil {
		t.Fatal("overflow accepted")
	}
}

func TestGroupRescan(t *testing.T) {
	f := sample(t)
	old, err := Read(t.Context(), "fixture", f)
	if err != nil {
		t.Fatal(err)
	}
	same, err := Merge(old, old)
	if err != nil || len(same) != 4 {
		t.Fatal(err)
	}
	copyRows := append([]Response(nil), old...)
	for i := range copyRows {
		copyRows[i].Group.CascadeID = "another"
	}
	merged, err := Merge(old, copyRows)
	if err != nil || len(merged) != 4 {
		t.Fatal(err)
	}
	f.Generators[0].RetryInfos = nil
	f.Generators[0].Usage.ResponseID = "other"
	summary, err := Read(t.Context(), "fixture", f)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = Merge(summary, old); err == nil {
		t.Fatal("cannot safely split prior aggregate")
	}
	changed := append([]Response(nil), summary...)
	changed[0].ID = "new-summary"
	if _, err = Merge(summary, changed); err == nil {
		t.Fatal("cannot count replacement summary as extra usage")
	}
	copyRows[0].Counts.Input++
	if _, err = Merge(old, copyRows); err == nil {
		t.Fatal("inconsistent copy")
	}
}
