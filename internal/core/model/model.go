// Package model defines the normalized usage event shared across sources.
package model

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/bits"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ywltby/tokenscope/internal/core/bigint"
)

const (
	UnknownProject = "(未知)"
	UnknownModel   = "unknown"
	// Codex permits a real model named "unknown" with its own rates.
	CodexUnknownModel = "(unknown)"
)

// The supported IDE version is part of the display name, never the stored ID.
const (
	AntigravityIDEVersion = "1.16.5"
	AntigravityIDEName    = "Antigravity IDE " + AntigravityIDEVersion
)

// AgentKind is the persistent identifier of a supported source.
type AgentKind string

const (
	ClaudeCode      AgentKind = "claude-code"
	Codex           AgentKind = "codex"
	WorkBuddy       AgentKind = "workbuddy"
	WorkBuddyAI     AgentKind = "workbuddy-ai"
	AntigravityCLI  AgentKind = "antigravity-cli"
	AntigravityIDE  AgentKind = "antigravity-ide"
	CodeBuddyCLI    AgentKind = "codebuddy-cli"
	ZCode           AgentKind = "zcode"
	DeepSeekHarness AgentKind = "deepseek-harness"
	MiMo            AgentKind = "mimo"
	Qoder           AgentKind = "qoder"
	QoderCN         AgentKind = "qoder-cn"
	OpenCode        AgentKind = "opencode"

	// DefaultAgentKind is only for callers requesting the historical default.
	// Invalid stored identifiers must never be interpreted as Claude Code.
	DefaultAgentKind = ClaudeCode
)

func (a AgentKind) String() string { return string(a) }

// HasModelLabel distinguishes a recorded routing label from a missing ID.
func (a AgentKind) HasModelLabel(raw string, missing bool) bool {
	return (a == Qoder || a == QoderCN) && missing && raw != "" && !a.IsUnknownModel(raw)
}

// IsUnknownModel identifies sources that explicitly preserve unlabelled usage.
func (a AgentKind) IsUnknownModel(raw string) bool {
	if a == Codex {
		return raw == CodexUnknownModel
	}
	if a != AntigravityCLI && a != AntigravityIDE && a != CodeBuddyCLI && a != ZCode && a != DeepSeekHarness && a != Qoder && a != QoderCN {
		return false
	}
	raw = strings.TrimSpace(raw)
	if len(raw) != len(UnknownModel) {
		return false
	}
	for i := range len(UnknownModel) {
		if raw[i]|0x20 != UnknownModel[i] {
			return false
		}
	}
	return true
}

var agentKinds = [...]AgentKind{ClaudeCode, Codex, WorkBuddy, WorkBuddyAI, AntigravityCLI, AntigravityIDE, CodeBuddyCLI, ZCode, DeepSeekHarness, MiMo, Qoder, QoderCN, OpenCode}

// AgentKinds returns the supported applications in display order.
func AgentKinds() [len(agentKinds)]AgentKind { return agentKinds }

func ParseAgentKind(text string) (AgentKind, error) {
	a := AgentKind(text)
	if slices.Contains(agentKinds[:], a) {
		return a, nil
	}
	return "", fmt.Errorf("未知应用标识: %q", text)
}

// DisabledApps freezes the dashboard exclusions by value. The zero value
// preserves unrestricted reads for callers outside the desktop dashboard.
type DisabledApps [len(agentKinds)]bool

func (d *DisabledApps) Set(app AgentKind, disabled bool) {
	if i := slices.Index(agentKinds[:], app); i >= 0 {
		d[i] = disabled
	}
}

func (d DisabledApps) Contains(app AgentKind) bool {
	i := slices.Index(agentKinds[:], app)
	return i >= 0 && d[i]
}

// Enabled returns the intersection of a single-app filter (nil means all)
// and the enabled apps. An empty result must match no rows.
func (d DisabledApps) Enabled(selected *AgentKind) []AgentKind {
	apps := make([]AgentKind, 0, len(agentKinds))
	for i, app := range agentKinds {
		if !d[i] && (selected == nil || *selected == app) {
			apps = append(apps, app)
		}
	}
	return apps
}

// ClaudeCopyEvidence describes a cross-session copy of a native observation.
type ClaudeCopyEvidence struct {
	RequestID string
	UUID      string
}

// CodexResponseIdentity identifies the original thread of a strong response.
type CodexResponseIdentity struct {
	ThreadID   string
	ResponseID string
}

// AntigravityIDEGroup is the durable evidence for one response group from a
// legacy Antigravity IDE conversation. Detailed means the group was expanded
// from response attempts; otherwise ResponseIDs holds the chosen summary ID.
type AntigravityIDEGroup struct {
	CascadeID, TrajectoryID, Kind string
	Index                         int
	Detailed                      bool
	ResponseIDs                   []string
}

// UsageEvent is one observation before global deduplication. Cache-write
// subdivisions are part of CacheWriteTokens, not additional token buckets.
type UsageEvent struct {
	TS                   time.Time
	Agent                AgentKind
	Model                string
	SessionID            string
	Project              string
	SessionInitialCWD    *string
	EventCWD             *string
	RecordID             string
	ClaudeCopy           *ClaudeCopyEvidence
	CodexResponse        *CodexResponseIdentity
	CodexLegacyOrigin    *string
	RequestSettings      RequestSettings `json:"request_settings,omitzero"`
	Line                 uint64
	SourcePath           string
	InputTokens          uint64
	OutputTokens         uint64
	CacheWriteTokens     uint64
	CacheReadTokens      uint64
	CacheWrite5m         uint64
	CacheWrite1h         uint64
	CacheWriteSplitKnown bool
	ModelMissing         bool
	CWDEvidence          string
	MiMoSource           string
	MiMoImported         bool
	MiMoPending          bool
	MiMoStepVerified     bool
	MiMoSignature        string
	MiMoUsageSignature   string
	MiMoSessionDirectory string
	MiMoDirectoryScope   string
	MiMoWorkspace        *MiMoWorkspaceContext `json:"-"`
	MiMoPendingReason    string
	MiMoZeroDirectory    bool
	MiMoCWDSource        *MiMoDirectorySource
	MiMoRootSource       *MiMoProjectSource
	MiMoUpdated          int64
	// ZCodeSessionPresent distinguishes a text session (including "") from SQL NULL.
	ZCodeSessionPresent bool
	// DSHAttempt distinguishes a provisional attempt from a settled message.
	DSHAttempt bool
	// DSHAddOnly prevents partial input from changing existing observations.
	DSHAddOnly        bool
	OpenCodeUpdatedMS int64 `json:",omitempty"`
	// QoderRevision carries the monotonic state.json revision for session ledger progression.
	QoderRevision int64
	// ObservedRequests is the deduplicated transcript count for a cumulative event.
	// Zero means there was no request evidence, so a nonzero event counts once.
	ObservedRequests int64
	SessionUsage     *SessionUsage `json:"-"`
	PartialUsage     bool          `json:"-"`
}

// MiMoWorkspaceContext is transient input for repairing pruned rows during
// this collection only. Neither the registry nor its links enter history.
type MiMoWorkspaceContext struct {
	Starts map[string]MiMoActorStart
}
type MiMoActorStart struct {
	ParentScope string
	CreatedMS   int64
}

// MiMoDirectorySource identifies an observation supplying a working
// directory. It is not part of the request or project identity.
type MiMoDirectorySource struct {
	RecordID  string
	CreatedMS int64
}

// MiMoPriorEvidence is specific to one file and request. A missing step
// cannot clear a known conflict or change a previously corroborated usage.
type MiMoPriorEvidence struct {
	UpdatedMS     int64
	PendingStep   bool
	VerifiedUsage string
}

func (p MiMoPriorEvidence) RequiresStep(signature string) bool {
	return p.PendingStep || p.VerifiedUsage != "" && p.VerifiedUsage != signature
}

// MiMoDirectoryObservation is a previously accepted direct observation.
// It may supply context after pruning, never a new usage event.
type MiMoDirectoryObservation struct {
	MiMoDirectorySource
	CWD, Signature string
	ZeroBase       *string
}

// MiMoProjectSource records the switch that established the project root.
// The preceding observation distinguishes a new switch from a pruned prefix.
type MiMoProjectSource struct {
	MiMoDirectorySource
	Previous *MiMoDirectorySource
}

// MiMoImportProof applies to one native request. Other databases need
// an identical message projection to establish that it is a mirror.
type MiMoImportProof struct {
	SourceKey, Signature string
}

func (p MiMoImportProof) Matches(sourceKey, signature string) bool {
	return p.SourceKey == sourceKey || p.Signature != "" && p.Signature == signature
}

var errTokenOverflow = errors.New("token count exceeds uint64")

// CheckedAddU64 fails instead of wrapping or saturating.
func CheckedAddU64(a, b uint64) (uint64, error) {
	sum, carry := bits.Add64(a, b, 0)
	if carry != 0 {
		return 0, errTokenOverflow
	}
	return sum, nil
}

func checkedSum(parts ...uint64) (uint64, error) {
	var sum uint64
	for _, part := range parts {
		next, err := CheckedAddU64(sum, part)
		if err != nil {
			return 0, err
		}
		sum = next
	}
	return sum, nil
}

// ValidateBuckets is the common boundary for events from logs or caches.
func (e UsageEvent) ValidateBuckets() error {
	if _, err := checkedSum(e.InputTokens, e.OutputTokens, e.CacheWriteTokens, e.CacheReadTokens); err != nil {
		return errors.New("四桶 token 总数超出可表示范围")
	}
	if _, err := checkedSum(e.InputTokens, e.CacheWriteTokens, e.CacheReadTokens); err != nil {
		return errors.New("prompt 计价基数超出可表示范围")
	}
	if e.CacheWriteSplitKnown {
		split, err := CheckedAddU64(e.CacheWrite5m, e.CacheWrite1h)
		if err != nil {
			return errors.New("缓存写分项之和超出可表示范围")
		}
		if split != e.CacheWriteTokens {
			return errors.New("缓存写分项之和与写总量不一致")
		}
	} else if e.CacheWrite5m != 0 || e.CacheWrite1h != 0 {
		return errors.New("未知分档的事件不得携带分项数值")
	}
	return nil
}

// IdentityPair keeps existing aliases for ordinary identifiers. The escaped
// pair contains no pipes, so it cannot collide with ANY legacy pair, including
// a pair that already contained a pipe in one of its fields.
func IdentityPair(first, second string) string {
	if !strings.Contains(first, "|") && !strings.Contains(second, "|") {
		return first + "|" + second
	}
	return "v2:" + hex.EncodeToString([]byte(first)) + ":" + hex.EncodeToString([]byte(second))
}

// CodexUsageAlias is the weak identity shared by native logs, cache and CCS.
func CodexUsageAlias(session, rawModel string, t TokenCounts) string {
	return fmt.Sprintf("%s|%d|%d|%d|%d", IdentityPair(session, rawModel), t.Input, t.Output, t.CacheWrite, t.CacheRead)
}

// NativeIdentity returns only a proven cross-source identity. Codex weak
// observations can participate in same-source replay, but have no alias here.
func (e UsageEvent) NativeIdentity() (scheme, value string, ok bool) {
	if e.Agent == ZCode {
		if strings.TrimSpace(e.RecordID) == "" || strings.IndexByte(e.RecordID, 0) >= 0 || !utf8.ValidString(e.RecordID) {
			return "", "", false
		}
		return "zcode-usage", e.RecordID, true
	}
	if e.Agent == AntigravityIDE {
		if strings.TrimSpace(e.RecordID) == "" || strings.IndexByte(e.RecordID, 0) >= 0 || !utf8.ValidString(e.RecordID) {
			return "", "", false
		}
		return "antigravity-ide-response", e.RecordID, true
	}
	if e.SessionID == "" || e.RecordID == "" {
		return "", "", false
	}
	switch e.Agent {
	case OpenCode:
		return "opencode-request", IdentityPair(e.SessionID, e.RecordID), true
	case MiMo:
		return "mimo-message", IdentityPair(e.SessionID, e.RecordID), true
	case ClaudeCode:
		return "claude-message", IdentityPair(e.SessionID, e.RecordID), true
	case Codex:
		thread := e.SessionID
		if e.CodexResponse != nil {
			thread = e.CodexResponse.ThreadID
		}
		if thread == "" {
			return "", "", false
		}
		// Preserve existing keys when the separator is unambiguous. In v2
		// the thread byte length fixes the split even for UTF-8 or pipes.
		if strings.Contains(thread, "|") || strings.Contains(e.RecordID, "|") {
			return "codex-response", "codex|2|" + strconv.Itoa(len(thread)) + ":" + thread + e.RecordID, true
		}
		return "codex-response", "codex|1|" + thread + "|" + e.RecordID, true
	case WorkBuddy, WorkBuddyAI:
		return "workbuddy-message", IdentityPair(e.SessionID, e.RecordID), true
	case AntigravityCLI:
		return "antigravity-cli-step", e.SessionID + "|" + e.RecordID, true
	case DeepSeekHarness:
		return e.dshIdentity()
	case CodeBuddyCLI:
		return e.codeBuddyIdentity()
	case Qoder, QoderCN:
		if strings.TrimSpace(e.SessionID) == "" || strings.TrimSpace(e.RecordID) == "" ||
			strings.IndexByte(e.SessionID, 0) >= 0 || strings.IndexByte(e.RecordID, 0) >= 0 ||
			!utf8.ValidString(e.SessionID) || !utf8.ValidString(e.RecordID) {
			return "", "", false
		}
		return "qoder-session", IdentityPair(e.SessionID, e.RecordID), true
	default:
		return "", "", false
	}
}

func (e UsageEvent) codeBuddyIdentity() (string, string, bool) {
	var fields []json.RawMessage
	var id string
	if json.Unmarshal([]byte(e.RecordID), &fields) != nil || len(fields) < 2 ||
		json.Unmarshal(fields[1], &id) != nil || strings.TrimSpace(id) == "" {
		return "", "", false
	}
	switch {
	case len(fields) == 3 && string(fields[0]) == `"step"`:
		step, err := strconv.ParseInt(string(fields[2]), 10, 64)
		if err == nil {
			value, _ := json.Marshal([3]any{e.SessionID, id, step})
			return "codebuddy-step", string(value), true
		}
	case len(fields) == 2 && string(fields[0]) == `"record"`:
		value, _ := json.Marshal([2]string{e.SessionID, id})
		return "codebuddy-record", string(value), true
	}
	return "", "", false
}

// TokenCounts holds the individually bounded buckets of a request or daily row.
type TokenCounts struct {
	Input                uint64
	Output               uint64
	CacheWrite           uint64
	CacheRead            uint64
	CacheWrite5m         uint64
	CacheWrite1h         uint64
	CacheWriteSplitKnown bool
}

func (e UsageEvent) TokenCounts() TokenCounts {
	return TokenCounts{
		Input: e.InputTokens, Output: e.OutputTokens,
		CacheWrite: e.CacheWriteTokens, CacheRead: e.CacheReadTokens,
		CacheWrite5m: e.CacheWrite5m, CacheWrite1h: e.CacheWrite1h,
		CacheWriteSplitKnown: e.CacheWriteSplitKnown,
	}
}

// Total counts exactly four buckets, not the subdivisions of cache writes.
func (c TokenCounts) Total() bigint.BigUint { return c.ToBig().Total() }

// PromptTokens is the comparison value for uint64 pricing thresholds. Single
// requests are already validated. Daily rows may overflow and compare above
// all uint64 thresholds just as in the historical implementation.
func (c TokenCounts) PromptTokens() uint64 {
	value, err := checkedSum(c.Input, c.CacheWrite, c.CacheRead)
	if err != nil {
		return ^uint64(0)
	}
	return value
}

func (c TokenCounts) empty() bool {
	return c.Input == 0 && c.Output == 0 && c.CacheWrite == 0 && c.CacheRead == 0
}

// CheckedAdd returns a new tuple, or an error on any individual overflow.
func (c TokenCounts) CheckedAdd(other TokenCounts) (TokenCounts, error) {
	var out TokenCounts
	for _, part := range [...]struct {
		dst  *uint64
		a, b uint64
	}{
		{&out.Input, c.Input, other.Input},
		{&out.Output, c.Output, other.Output},
		{&out.CacheWrite, c.CacheWrite, other.CacheWrite},
		{&out.CacheRead, c.CacheRead, other.CacheRead},
		{&out.CacheWrite5m, c.CacheWrite5m, other.CacheWrite5m},
		{&out.CacheWrite1h, c.CacheWrite1h, other.CacheWrite1h},
	} {
		sum, err := CheckedAddU64(part.a, part.b)
		if err != nil {
			return TokenCounts{}, err
		}
		*part.dst = sum
	}
	out.CacheWriteSplitKnown = combineSplitKnown(c.empty(), other.empty(), c.CacheWriteSplitKnown, other.CacheWriteSplitKnown)
	return out, nil
}

func (c TokenCounts) MarshalJSON() ([]byte, error) {
	// The representation is identical for small and promoted counters.
	return json.Marshal(c.ToBig())
}

// ToBig converts all six fields to their exact aggregate representation.
func (c TokenCounts) ToBig() BigTokenCounts {
	return BigTokenCounts{
		Input:                bigint.FromUint64(c.Input),
		Output:               bigint.FromUint64(c.Output),
		CacheWrite:           bigint.FromUint64(c.CacheWrite),
		CacheRead:            bigint.FromUint64(c.CacheRead),
		CacheWrite5m:         bigint.FromUint64(c.CacheWrite5m),
		CacheWrite1h:         bigint.FromUint64(c.CacheWrite1h),
		CacheWriteSplitKnown: c.CacheWriteSplitKnown,
	}
}

// BigTokenCounts aggregates the same buckets without a uint64 upper limit.
type BigTokenCounts struct {
	Input                bigint.BigUint `json:"input"`
	Output               bigint.BigUint `json:"output"`
	CacheWrite           bigint.BigUint `json:"cache_write"`
	CacheRead            bigint.BigUint `json:"cache_read"`
	CacheWrite5m         bigint.BigUint `json:"cache_write_5m"`
	CacheWrite1h         bigint.BigUint `json:"cache_write_1h"`
	CacheWriteSplitKnown bool           `json:"cache_write_split_known"`
}

func (c BigTokenCounts) empty() bool {
	return c.Input.IsZero() && c.Output.IsZero() && c.CacheWrite.IsZero() && c.CacheRead.IsZero()
}

// AddCounts returns a new exact aggregate without mutating either operand.
func (c BigTokenCounts) AddCounts(other TokenCounts) BigTokenCounts {
	return c.Add(other.ToBig())
}

// Add returns the exact aggregate of two groups.
func (c BigTokenCounts) Add(other BigTokenCounts) BigTokenCounts {
	return BigTokenCounts{
		Input:                c.Input.Add(other.Input),
		Output:               c.Output.Add(other.Output),
		CacheWrite:           c.CacheWrite.Add(other.CacheWrite),
		CacheRead:            c.CacheRead.Add(other.CacheRead),
		CacheWrite5m:         c.CacheWrite5m.Add(other.CacheWrite5m),
		CacheWrite1h:         c.CacheWrite1h.Add(other.CacheWrite1h),
		CacheWriteSplitKnown: combineSplitKnown(c.empty(), other.empty(), c.CacheWriteSplitKnown, other.CacheWriteSplitKnown),
	}
}

func (c BigTokenCounts) Total() bigint.BigUint {
	return c.Input.Add(c.Output).Add(c.CacheWrite).Add(c.CacheRead)
}

// HeapBytes accounts for storage retained beyond the inlined group.
func (c BigTokenCounts) HeapBytes() int {
	return c.Input.HeapBytes() + c.Output.HeapBytes() + c.CacheWrite.HeapBytes() +
		c.CacheRead.HeapBytes() + c.CacheWrite5m.HeapBytes() + c.CacheWrite1h.HeapBytes()
}

func combineSplitKnown(leftEmpty, rightEmpty, leftKnown, rightKnown bool) bool {
	if leftEmpty {
		return rightKnown
	}
	if rightEmpty {
		return leftKnown
	}
	return leftKnown && rightKnown
}
