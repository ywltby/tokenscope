package qoder

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"math/big"
	"slices"
	"strings"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/source"
)

// TranscriptEvidence contains only the projection needed for a session event.
// The transient request/message IDs never leave the reader.
type TranscriptEvidence struct {
	Rows        []model.SessionRequest
	latestIndex int
}

type assistantRecord struct {
	Type      string          `json:"type"`
	Timestamp json.RawMessage `json:"timestamp"`
	Window    uint64          `json:"contextWindow"`
	SessionID string          `json:"sessionId"`
	Sidechain bool            `json:"isSidechain"`
	APIError  bool            `json:"isApiErrorMessage"`
	RequestID string          `json:"requestId"`
	Anchor    struct {
		RequestID string `json:"requestId"`
	} `json:"requestTokenAnchor"`
	Message struct {
		ID    string          `json:"id"`
		Model string          `json:"model"`
		Usage json.RawMessage `json:"usage"`
	} `json:"message"`
}

// ReadTranscript links streaming blocks before projecting per-request metadata.
// Only IDs in the same main conversation can be joined.
func ReadTranscript(ctx context.Context, r io.Reader, sessionID, latest string) (TranscriptEvidence, error) {
	var out TranscriptEvidence
	type record struct {
		id     string
		detail model.SessionRequest
		usage  TokenUsage
		merged bool
	}
	requests := map[string]*record{}
	messages := map[string]*record{}
	var ordered []*record
	var window uint64
	var cutoff int
	var last *record
	err := source.ForEachLine(r, func(line string, _ uint64) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		var row assistantRecord
		if json.Unmarshal([]byte(line), &row) != nil {
			return nil
		}
		if row.Type == "runtime-config" && (row.SessionID == sessionID || row.SessionID == "") {
			window = row.Window
			return nil
		}
		if row.Type != "assistant" || row.SessionID != sessionID || row.APIError || row.Sidechain || row.Message.Model == "<synthetic>" {
			return nil
		}
		// Optional counters can be malformed even when the request ID and
		// model are usable. Decode them separately from request identity.
		var u struct {
			RequestID string      `json:"request_id"`
			Ratio     json.Number `json:"context_usage_ratio"`
		}
		var counters TokenUsage
		if len(row.Message.Usage) > 0 {
			if json.Unmarshal(row.Message.Usage, &u) != nil {
				u.Ratio = ""
			}
			if json.Unmarshal(row.Message.Usage, &counters) != nil {
				counters = TokenUsage{}
			}
		}
		rid := strings.TrimSpace(row.Anchor.RequestID)
		if rid == "" {
			rid = strings.TrimSpace(u.RequestID)
		}
		if rid == "" {
			rid = strings.TrimSpace(row.RequestID)
		}
		mid := strings.TrimSpace(row.Message.ID)
		if rid == "" && mid == "" {
			return nil
		}
		entry, prior := requests[rid], messages[mid]
		if prior != nil && (rid == "" || prior.id == "" || prior.id == rid) {
			if entry == nil {
				entry = prior
			} else if entry != prior {
				prior.merged = true
				if entry.detail.Model == "" {
					entry.detail.Model = prior.detail.Model
				}
				if prior.detail.Prompt != 0 && entry.detail.Prompt == 0 {
					entry.detail.Prompt = prior.detail.Prompt
				}
				if entry.detail.TS.IsZero() || !prior.detail.TS.IsZero() && prior.detail.TS.Before(entry.detail.TS) {
					entry.detail.TS = prior.detail.TS
				}
				if entry.usage == (TokenUsage{}) {
					entry.usage = prior.usage
				}
			}
		}
		if entry == nil {
			entry = &record{}
			ordered = append(ordered, entry)
		}
		if rid != "" {
			requests[rid] = entry
			entry.id = rid
		}
		if mid != "" {
			messages[mid] = entry
		}
		var stamp string
		if json.Unmarshal(row.Timestamp, &stamp) == nil {
			if ts, err := parseOptionalTime(stamp); err == nil && !ts.IsZero() && (entry.detail.TS.IsZero() || ts.Before(entry.detail.TS)) {
				entry.detail.TS = ts
			}
		}
		if raw := modelLabel(row.Message.Model); raw != "" {
			entry.detail.Model = raw
		}
		if counters != (TokenUsage{}) {
			entry.usage = counters
		}
		if window > 0 && u.Ratio != "" {
			entry.detail.Prompt = exactInput(u.Ratio, window)
		}
		if latest != "" && (entry.id == latest || mid == latest) {
			cutoff = len(ordered)
			last = entry
		}
		return nil
	})
	if err != nil {
		return TranscriptEvidence{}, err
	}
	if cutoff != 0 {
		ordered = ordered[:cutoff]
	}
	for _, item := range ordered {
		if item.merged {
			continue
		}
		if item == last {
			out.latestIndex = len(out.Rows) + 1
		}
		if counts, err := item.usage.NormalizedBuckets(); err == nil && item.usage != (TokenUsage{}) {
			setCounts(&item.detail, counts)
		}
		out.Rows = append(out.Rows, item.detail)
	}
	return out, nil
}

// A rounded ratio or an absent window cannot establish a token count.
func exactInput(ratio json.Number, window uint64) uint64 {
	if len(ratio) > 32 || strings.ContainsAny(string(ratio), "eE") {
		return 0
	}
	value, ok := new(big.Rat).SetString(string(ratio))
	if !ok || value.Sign() <= 0 {
		return 0
	}
	value.Mul(value, new(big.Rat).SetUint64(window))
	if !value.IsInt() || !value.Num().IsUint64() || value.Num().Uint64() > window {
		return 0
	}
	return value.Num().Uint64()
}

func setCounts(row *model.SessionRequest, c model.TokenCounts) {
	row.Input, row.Output, row.Write, row.Read, row.Known = c.Input, c.Output, c.CacheWrite, c.CacheRead, true
}

// Reconcile each bucket with the ledger. Never sum a second copy of the same
// usage or distribute an unmatched balance in proportion to request counts.
func (e TranscriptEvidence) usage(total model.TokenCounts, latest TokenUsage) *model.SessionUsage {
	if len(e.Rows) == 0 {
		return nil
	}
	rows := slices.Clone(e.Rows)
	var sum model.TokenCounts
	var prompt uint64
	full, inputs := true, true
	for _, r := range rows {
		next, err := sum.CheckedAdd(r.Counts())
		full = full && r.Known && err == nil
		sum = next
		prompt, err = model.CheckedAddU64(prompt, r.Prompt)
		inputs = inputs && r.Prompt > 0 && err == nil
	}
	full = full && sum == total
	inputs = inputs && total.CacheWrite == 0 && prompt == total.PromptTokens()
	for i := range rows {
		if !full {
			rows[i] = model.SessionRequest{TS: rows[i].TS, Model: rows[i].Model, Prompt: rows[i].Prompt}
		}
		if !inputs || full {
			rows[i].Prompt = 0
		}
	}
	if !full && e.latestIndex > 0 && latest != (TokenUsage{}) {
		if c, err := latest.NormalizedBuckets(); err == nil && c.Input <= total.Input && c.Output <= total.Output && c.CacheWrite <= total.CacheWrite && c.CacheRead <= total.CacheRead {
			dst := &rows[e.latestIndex-1]
			setCounts(dst, c)
			dst.Prompt = 0
		}
	}
	// Every bucket is bounded by total above.
	usage, _ := model.NewSessionUsage(rows, total)
	return usage
}

func (in *sessionInput) evidence(ctx context.Context, s Session) (TranscriptEvidence, error) {
	f, err := in.openTranscript()
	if errors.Is(err, fs.ErrNotExist) {
		return TranscriptEvidence{}, nil
	}
	if err != nil {
		return TranscriptEvidence{}, err
	}
	// Directory discovery can have consumed a buffered prefix of this descriptor.
	if _, err = f.Seek(0, io.SeekStart); err != nil {
		return TranscriptEvidence{}, err
	}
	return ReadTranscript(ctx, f, s.SessionID, s.Usage.LatestRequestID)
}
