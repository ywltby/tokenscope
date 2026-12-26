package model

import (
	"encoding/json"
	"errors"
	"time"
)

// SessionRequest preserves the reported ID and the usage supported by this
// particular response. An absent counter is unknown, not a measured zero.
type SessionRequest struct {
	TS     time.Time `json:"ts,omitzero"`
	Model  string    `json:"model"`
	Input  uint64    `json:"input,omitempty"`
	Output uint64    `json:"output,omitempty"`
	Write  uint64    `json:"write,omitempty"`
	Read   uint64    `json:"read,omitempty"`
	Known  bool      `json:"known,omitempty"`
	Prompt uint64    `json:"prompt,omitempty"`
}

func (r SessionRequest) Counts() TokenCounts {
	return TokenCounts{Input: r.Input, Output: r.Output, CacheWrite: r.Write, CacheRead: r.Read}
}

type ModelUsage struct {
	Model    string
	Requests int64
	Tokens   TokenCounts
	Partial  bool
}

// SessionUsage indexes a single ledger without duplicating its additive facts.
type SessionUsage struct {
	Rows      []SessionRequest
	Models    []ModelUsage
	Remainder TokenCounts
}

func NewSessionUsage(rows []SessionRequest, total TokenCounts) (*SessionUsage, error) {
	if len(rows) == 0 {
		return nil, nil
	}
	usage := &SessionUsage{Rows: rows, Remainder: total}
	positions := map[string]int{}
	for _, r := range rows {
		index, ok := positions[r.Model]
		if !ok {
			index = len(usage.Models)
			positions[r.Model] = index
			usage.Models = append(usage.Models, ModelUsage{Model: r.Model})
		}
		part := &usage.Models[index]
		part.Requests++
		if !r.Known {
			part.Partial = true
			continue
		}
		left := &usage.Remainder
		if r.Input > left.Input || r.Output > left.Output || r.Write > left.CacheWrite || r.Read > left.CacheRead {
			return nil, errors.New("逐请求用量超出会话累计")
		}
		left.Input -= r.Input
		left.Output -= r.Output
		left.CacheWrite -= r.Write
		left.CacheRead -= r.Read
		var err error
		if part.Tokens, err = part.Tokens.CheckedAdd(r.Counts()); err != nil {
			return nil, err
		}
	}
	// A sole recorded model owns the complete session even if individual
	// responses have no breakdown. Keep their missing values in Rows.
	if len(usage.Models) == 1 {
		usage.Models[0].Tokens = total
		usage.Models[0].Partial = false
	}
	return usage, nil
}

func (s *SessionUsage) Encode() string {
	if s == nil {
		return ""
	}
	data, _ := json.Marshal(s.Rows) // Only strings, unsigned integers and booleans.
	return string(data)
}

func (e *UsageEvent) LoadSessionUsage(data string) error {
	if data == "" {
		return nil
	}
	var rows []SessionRequest
	if err := json.Unmarshal([]byte(data), &rows); err != nil {
		return err
	}
	if int64(len(rows)) != e.ObservedRequests {
		return errors.New("会话明细与请求数不一致")
	}
	var err error
	e.SessionUsage, err = NewSessionUsage(rows, e.TokenCounts())
	return err
}
