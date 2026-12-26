// Package dedupe consolidates observations across source roots before they
// are written to history. It does not decide which files a source may read.
package dedupe

import (
	"math/bits"

	"github.com/ywltby/tokenscope/internal/core/model"
)

type DropCount struct {
	Agent model.AgentKind
	Count uint64
}

// Copy preserves the source and alias evidence from a Claude observation
// that was merged into the event at KeptIndex in Result.Events.
type Copy struct {
	KeptIndex int
	Event     model.UsageEvent
}

type Result struct {
	Events                  []model.UsageEvent
	Dropped                 []DropCount
	Copies                  []Copy
	ClaudeObservations      []model.UsageEvent // other reads of a session's terminal message
	WorkBuddyEarlier        []int              // input indexes of collision evidence or other candidate files
	AntigravityObservations []model.UsageEvent
	DSHObservations         []model.UsageEvent
	CodeBuddyObservations   []model.UsageEvent // distinct observations other than the representative
}

type strongKey struct {
	agent           model.AgentKind
	session, record string
}

type codeBuddyReplayKey struct {
	event              model.UsageEvent
	initial, cwd       string
	hasInitial, hasCWD bool
}

func codeBuddyReplay(e model.UsageEvent) codeBuddyReplayKey {
	k := codeBuddyReplayKey{event: e}
	if e.SessionInitialCWD != nil {
		k.initial, k.hasInitial = *e.SessionInitialCWD, true
	}
	if e.EventCWD != nil {
		k.cwd, k.hasCWD = *e.EventCWD, true
	}
	k.event.SessionInitialCWD, k.event.EventCWD = nil, nil
	k.event.TS = e.TS.Round(0).UTC()
	return k
}

type weakCodexKey struct {
	session, model                  string
	input, output, write, cacheRead uint64
}

type agFileKey struct {
	session, record, path string
}

func fileKey(e model.UsageEvent) agFileKey {
	return agFileKey{e.SessionID, e.RecordID, e.SourcePath}
}

// Events applies the agent-specific identity, then merges independently
// evidenced Claude copies across sessions. Input is not modified. Retained
// events and losing observations kept for history remain in source order.
func Events(input []model.UsageEvent) Result {
	if len(input) == 0 {
		return Result{}
	}
	dropped := make(map[model.AgentKind]uint64)
	dead := make([]bool, len(input))
	deadCount := 0
	drop := func(i int) {
		dead[i] = true
		deadCount++
		dropped[input[i].Agent]++
	}

	// Each Antigravity file contributes only its terminal observation per
	// step. An equal physical line favors the later occurrence, as in Rust.
	agLatest := make(map[agFileKey]int)
	for i, e := range input {
		if e.Agent != model.AntigravityCLI {
			continue
		}
		key := fileKey(e)
		if old, exists := agLatest[key]; exists {
			if e.Line < input[old].Line {
				drop(i)
				continue
			}
			drop(old)
		}
		agLatest[key] = i
	}

	strong := make(map[strongKey]int)
	weak := make(map[weakCodexKey]int)
	for i, e := range input {
		if dead[i] {
			continue
		}
		if e.Agent == model.Codex && e.CodexResponse == nil {
			// Neither response IDs nor model equivalence rules substitute
			// for an old record's exact weak replay fingerprint.
			key := weakCodexKey{e.SessionID, e.Model, e.InputTokens, e.OutputTokens, e.CacheWriteTokens, e.CacheReadTokens}
			if old, exists := weak[key]; exists {
				if !NativeWins(e, input[old]) {
					drop(i)
					continue
				}
				drop(old)
			}
			weak[key] = i
			continue
		}
		var wins func(model.UsageEvent, model.UsageEvent) bool
		switch e.Agent {
		case model.ZCode, model.MiMo, model.Qoder, model.QoderCN, model.OpenCode:
			// The history transaction compares every physical ledger against
			// the accepted owner, including mirrors seen together this round.
			continue
		case model.AntigravityIDE:
			// Response ID alone is the strong identity. History compares full
			// facts before merging copies from multiple files.
			continue
		case model.DeepSeekHarness:
			wins = func(a, b model.UsageEvent) bool { return a.DSHOrder().Compare(b.DSHOrder()) > 0 }
		case model.ClaudeCode:
			wins = ClaudeWins
		case model.WorkBuddy, model.WorkBuddyAI, model.Codex:
			wins = NativeWins
		case model.AntigravityCLI, model.CodeBuddyCLI:
			wins = latestSourceKeyWins
		default:
			continue
		}
		key := strongKey{e.Agent, e.SessionID, e.RecordID}
		if old, exists := strong[key]; exists {
			if !wins(e, input[old]) {
				drop(i)
				continue
			}
			drop(old)
		}
		strong[key] = i
	}

	// The copy digest includes timestamp, model, four buckets and known
	// split evidence. It does not infer a relationship from name or usage.
	type copyGroup struct {
		best   int
		others []int
	}
	groups := make(map[string]copyGroup)
	for i, e := range input {
		if dead[i] || e.Agent != model.ClaudeCode {
			continue
		}
		_, key, ok := e.CopyIdentity()
		if !ok {
			continue
		}
		g, exists := groups[key]
		if !exists {
			g.best = i
		} else if EarlierCopyRepresentative(e, input[g.best]) {
			g.others = append(g.others, g.best)
			g.best = i
		} else {
			g.others = append(g.others, i)
		}
		groups[key] = g
	}

	copyRep := make(map[int]int)
	newIndex := make(map[int]int)
	for _, g := range groups {
		if len(g.others) == 0 {
			continue
		}
		newIndex[g.best] = -1
		for _, i := range g.others {
			copyRep[i] = g.best
			drop(i)
		}
	}

	out := Result{Events: make([]model.UsageEvent, 0, len(input)-deadCount)}
	var codeBuddySeen map[codeBuddyReplayKey]bool
	for i, e := range input {
		if !dead[i] {
			if _, isRepresentative := newIndex[i]; isRepresentative {
				newIndex[i] = len(out.Events)
			}
			out.Events = append(out.Events, e)
		} else if rep, isCopy := copyRep[i]; isCopy {
			out.Copies = append(out.Copies, Copy{KeptIndex: rep, Event: e})
		} else if e.Agent == model.ClaudeCode {
			out.ClaudeObservations = append(out.ClaudeObservations, e)
		} else if e.Agent == model.WorkBuddy || e.Agent == model.WorkBuddyAI {
			// Even an ordinary observation may become the terminal if a
			// different file disappears before a pending split is proved.
			winner := strong[strongKey{e.Agent, e.SessionID, e.RecordID}]
			if e.HasFingerprintSeparator() || e.SourcePath != input[winner].SourcePath {
				out.WorkBuddyEarlier = append(out.WorkBuddyEarlier, i)
			}
		} else if e.Agent == model.DeepSeekHarness {
			out.DSHObservations = append(out.DSHObservations, e)
		} else if e.Agent == model.AntigravityCLI && agLatest[fileKey(e)] == i {
			out.AntigravityObservations = append(out.AntigravityObservations, e)
		} else if e.Agent == model.CodeBuddyCLI {
			rep := input[strong[strongKey{e.Agent, e.SessionID, e.RecordID}]]
			key := codeBuddyReplay(e)
			if key == codeBuddyReplay(rep) || codeBuddySeen[key] {
				continue
			}
			if codeBuddySeen == nil {
				codeBuddySeen = make(map[codeBuddyReplayKey]bool)
			}
			codeBuddySeen[key] = true
			out.CodeBuddyObservations = append(out.CodeBuddyObservations, e)
		}
	}
	for i := range out.Copies {
		out.Copies[i].KeptIndex = newIndex[out.Copies[i].KeptIndex]
	}
	for _, app := range [...]model.AgentKind{model.ClaudeCode, model.Codex, model.WorkBuddy, model.WorkBuddyAI, model.AntigravityCLI, model.CodeBuddyCLI, model.DeepSeekHarness} {
		if count := dropped[app]; count != 0 {
			out.Dropped = append(out.Dropped, DropCount{Agent: app, Count: count})
		}
	}
	return out
}

// ClaudeWins ranks native observations within one session and message.
// The source line is a number, even when a historical key encodes it as text.
func ClaudeWins(a, b model.UsageEvent) bool { return NativeWins(a, b) }

// EarlierCopyRepresentative selects the session and its entire project context
// only after both terminal observations have proved the same copy identity.
func EarlierCopyRepresentative(a, b model.UsageEvent) bool {
	if a.SessionID != b.SessionID {
		return a.SessionID < b.SessionID
	}
	if a.SourcePath != b.SourcePath {
		return a.SourcePath < b.SourcePath
	}
	return a.Line < b.Line
}

// totalWide compares the full four-bucket sum without wrapping even if a
// direct caller passes an otherwise out-of-range event.
func totalWide(e model.UsageEvent) (hi, lo uint64) {
	for _, v := range [...]uint64{e.InputTokens, e.OutputTokens, e.CacheWriteTokens, e.CacheReadTokens} {
		next, carry := bits.Add64(lo, v, 0)
		hi, lo = hi+carry, next
	}
	return hi, lo
}

func compareTotals(a, b model.UsageEvent) int {
	ah, al := totalWide(a)
	bh, bl := totalWide(b)
	switch {
	case ah > bh || (ah == bh && al > bl):
		return 1
	case ah < bh || (ah == bh && al < bl):
		return -1
	default:
		return 0
	}
}

func sameInstantWins(a, b model.UsageEvent) bool {
	if n := compareTotals(a, b); n != 0 {
		return n > 0
	}
	if a.SourcePath != b.SourcePath {
		return a.SourcePath > b.SourcePath
	}
	return a.Line > b.Line
}

// NativeWins compares two observations of one Claude Code, WorkBuddy or
// Codex request. Codex keeps its original completion time on replay.
func NativeWins(a, b model.UsageEvent) bool {
	if n := a.TS.Round(0).Compare(b.TS.Round(0)); n != 0 {
		if a.Agent == model.Codex {
			return n < 0
		}
		return n > 0
	}
	return sameInstantWins(a, b)
}

func latestSourceKeyWins(a, b model.UsageEvent) bool {
	if n := a.TS.Round(0).Compare(b.TS.Round(0)); n != 0 {
		return n > 0
	}
	if n := compareTotals(a, b); n != 0 {
		return n > 0
	}
	return a.NativeSourceKey() > b.NativeSourceKey()
}
