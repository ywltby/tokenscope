package deepseekharness

import (
	"fmt"
	"strings"
	"testing"
)

func referencedMessage(seq, step, tokens int, refs string) string {
	row := strings.Replace(fmt.Sprintf(message, seq, tokens), `"step":1`, fmt.Sprintf(`"step":%d`, step), 1)
	return strings.Replace(row, `"data":`, `"sourceEventSeqs":`+refs+`,"data":`, 1)
}

func TestInheritedAttemptCannotCrossSeedLength(t *testing.T) {
	const seeded = `{"type":"session","version":1,"id":"s","seedLength":1}`
	for _, tc := range []struct {
		name string
		tail []string
	}{
		{"message", []string{referencedMessage(1, 1, 50, "[0]")}},
		{"second chunk", []string{fmt.Sprintf(chunk, 1), referencedMessage(2, 1, 50, "[0,1]")}},
		{"packed chunks", []string{`{"type":"text-chunks","seq0":1,"time0":3,"data":{"turn":1,"step":1,"texts":["a","b"],"dt":[2]}}`, referencedMessage(3, 1, 50, "[[0,2]]")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows := append([]string{seeded, fmt.Sprintf(chunk, 0)}, tc.tail...)
			p := parseRows(t, rows...)
			if !p.PendingTail || p.Stats.BadLines != 1 || len(p.Events)+len(p.DSHZeros) > 0 {
				t.Fatalf("crossed seed: %+v", p)
			}
		})
	}
	p := parseRows(t, seeded, fmt.Sprintf(chunk, 0), referencedMessage(1, 1, 50, "[]"))
	if p.PendingTail || len(p.Events) != 1 || p.Events[0].InputTokens != 50 {
		t.Fatalf("new independent message: %+v", p)
	}
	p = parseRows(t, seeded, fmt.Sprintf(chunk, 0), referencedMessage(1, 2, 50, "[0]"))
	if p.PendingTail || len(p.Events) != 1 || p.Events[0].InputTokens != 50 {
		t.Fatalf("different step: %+v", p)
	}
}

func TestLegacyMessageRequiresExactReference(t *testing.T) {
	const unrelated = `{"type":"tool/result","seq":1,"data":{}}`
	for _, row := range []string{referencedMessage(2, 1, 0, "[1]"), fmt.Sprintf(message, 2, 0)} {
		p := parseRows(t, header0, fmt.Sprintf(chunk, 0), unrelated, row)
		if !p.PendingTail || p.Stats.BadLines != 1 || len(p.Events)+len(p.DSHZeros) > 0 {
			t.Fatalf("unrelated reference: %+v", p)
		}
	}
	p := parseRows(t, header0, fmt.Sprintf(chunk, 0), unrelated, referencedMessage(2, 1, 0, "[]"))
	if p.PendingTail || len(p.DSHZeros) != 1 {
		t.Fatalf("explicit empty reference: %+v", p)
	}
	p = parseRows(t, header0, fmt.Sprintf(chunk, 0), unrelated, referencedMessage(2, 2, 0, "[1]"))
	if p.PendingTail || len(p.DSHZeros) != 1 || len(p.Events) != 1 || !p.Events[0].DSHAttempt {
		t.Fatalf("other coordinates: %+v", p)
	}
}

func TestCurrentInvalidReferencesProtectOnlyAffectedSlot(t *testing.T) {
	p := parseRows(t, header4, fmt.Sprintf(attempt, 80), referencedMessage(1, 1, 0, "[[5,2]]"), referencedMessage(2, 2, 17, "[0]"))
	if p.PendingTail || !p.DSHDamaged || p.Stats.BadLines != 1 || len(p.DSHZeros) != 0 || len(p.Events) != 1 || p.Events[0].InputTokens != 17 {
		t.Fatalf("invalid reference: %+v", p)
	}
}
