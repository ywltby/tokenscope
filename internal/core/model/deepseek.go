package model

import (
	"cmp"
	"encoding/json"
	"strconv"
	"strings"
	"time"
)

func (e UsageEvent) dshIdentity() (string, string, bool) {
	var parts []json.RawMessage
	if json.Unmarshal([]byte(e.RecordID), &parts) != nil {
		return "", "", false
	}
	switch {
	case len(parts) == 4 && string(parts[0]) == `"slot"`:
		var n [3]uint64
		for i := range n {
			v, err := strconv.ParseUint(string(parts[i+1]), 10, 64)
			if err != nil {
				return "", "", false
			}
			n[i] = v
		}
		b, _ := json.Marshal([4]any{e.SessionID, n[0], n[1], n[2]})
		return "dsh-slot", string(b), true
	case len(parts) == 2 && string(parts[0]) == `"compact"` && !e.DSHAttempt:
		var id string
		if json.Unmarshal(parts[1], &id) == nil && strings.TrimSpace(id) != "" {
			b, _ := json.Marshal([2]string{e.SessionID, id})
			return "dsh-compaction", string(b), true
		}
	}
	return "", "", false
}

// DSHOrder is shared by in-memory and persisted arbitration. A zero
// observation has a timestamp and rank just like a positive observation.
type DSHOrder struct {
	Rank   int
	TS     time.Time
	Tokens TokenCounts
	Key    string
}

func (e UsageEvent) DSHOrder() DSHOrder {
	rank := 2
	if e.DSHAttempt {
		rank = 1
	}
	return DSHOrder{rank, e.TS, e.TokenCounts(), e.NativeSourceKey()}
}
func (a DSHOrder) Compare(b DSHOrder) int {
	if n := cmp.Compare(a.Rank, b.Rank); n != 0 {
		return n
	}
	if n := a.TS.Compare(b.TS); n != 0 {
		return n
	}
	if n := a.Tokens.Total().Cmp(b.Tokens.Total()); n != 0 {
		return n
	}
	return strings.Compare(a.Key, b.Key)
}
