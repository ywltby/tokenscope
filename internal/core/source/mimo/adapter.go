// Package mimo projects native Xiaomi MiMo assistant usage from a single
// protected main/WAL snapshot. No prompt, reply or tool payload is retained.
package mimo

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ncruces/go-sqlite3"
	"github.com/ywltby/tokenscope/internal/core/acceptance"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/source"
	"github.com/ywltby/tokenscope/internal/core/source/discovery"
	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
)

const (
	ParseRevision        = "mimo-v3"
	MaxFileEvents        = 100_000
	MaxFileBytes   int64 = 64 << 20
	MaxRoundEvents       = 200_000
	MaxRoundBytes  int64 = 128 << 20
	maxRow               = 16 << 20
	maxText              = 64 << 10
)

var (
	ErrBudget = errors.New("MiMo snapshot staging limit exceeded")
	ErrSchema = errors.New("unsupported MiMo database layout")
)

// BudgetError identifies the first refused observation, byte or JSON row.
// Per-round totals are reconstructed by the caller from earlier files.
type BudgetError struct {
	Actual, Limit int64
	Unit          string
}

func (e *BudgetError) Error() string {
	return fmt.Sprintf("%v: %d %s > %d", ErrBudget, e.Actual, e.Unit, e.Limit)
}

func (e *BudgetError) Unwrap() error { return ErrBudget }

type Result struct {
	source.FileParse
	Capture                             sqliteengine.CaptureStats
	Deferred                            []model.UsageEvent
	Parts                               uint64
	SizeBytes                           uint64
	StagedBytes                         int64
	Imported                            []model.UsageEvent
	Pending, Unverified, Forks          uint64
	MissingModels, MissingDirs, MaxMode uint64
	ZeroFailures                        uint64
	UsageIssues                         [usageIssueCount]uint64
}

type key struct{ session, id string }

type usage struct{ Input, Output, Reasoning, Read, Write uint64 }

func (u usage) counts() model.TokenCounts {
	return model.TokenCounts{Input: u.Input, Output: u.Output + u.Reasoning, CacheRead: u.Read, CacheWrite: u.Write}
}

// Report the first reason for rejecting a message's token projection.
// Each rejected message contributes to exactly one counter.
type usageIssue uint8

const (
	validUsage usageIssue = iota
	UsageMissing
	UsageNegative
	UsageInvalid
	UsageOverflow
	UsageTotalMismatch
	usageIssueCount
)

func parseCount(raw jsontext.Value) (uint64, usageIssue) {
	if len(raw) == 0 {
		return 0, UsageMissing
	}
	if raw[0] == '-' {
		return 0, UsageNegative
	}
	if raw.Kind() != '0' || bytes.ContainsAny(raw, ".eE") {
		return 0, UsageInvalid
	}
	n, err := strconv.ParseUint(string(raw), 10, 64)
	if err != nil {
		return 0, UsageOverflow
	}
	return n, validUsage
}

// json/v2 rejects duplicate names and invalid UTF-8. Keep numeric lexemes
// intact until ParseUint so JSON1 and float64 cannot round a token count.
func parseUsage(raw []byte) (usage, usageIssue) {
	var fields struct {
		Input     jsontext.Value `json:"input"`
		Output    jsontext.Value `json:"output"`
		Reasoning jsontext.Value `json:"reasoning"`
		Total     jsontext.Value `json:"total"`
		Cache     struct {
			Read  jsontext.Value `json:"read"`
			Write jsontext.Value `json:"write"`
		} `json:"cache"`
	}
	if len(raw) == 0 {
		return usage{}, UsageMissing
	}
	if json.Unmarshal(raw, &fields) != nil {
		return usage{}, UsageInvalid
	}
	var u usage
	var total uint64
	for _, field := range [...]struct {
		raw jsontext.Value
		out *uint64
	}{
		{fields.Input, &u.Input}, {fields.Output, &u.Output}, {fields.Reasoning, &u.Reasoning},
		{fields.Cache.Read, &u.Read}, {fields.Cache.Write, &u.Write},
	} {
		n, issue := parseCount(field.raw)
		if issue != validUsage {
			return usage{}, issue
		}
		*field.out = n
		var err error
		total, err = model.CheckedAddU64(total, n)
		if err != nil {
			return usage{}, UsageOverflow
		}
	}
	if fields.Total != nil {
		n, issue := parseCount(fields.Total)
		if issue != validUsage {
			return usage{}, issue
		}
		if n != total {
			return usage{}, UsageTotalMismatch
		}
	}
	return u, validUsage
}

type step struct {
	session  string
	value    usage
	invalid  bool
	multiple bool
}

type actor struct {
	parent  string
	started int64
}

type session struct {
	directory string
	created   int64
}

type ledger struct {
	Result
	ctx            context.Context
	path, identity string
	bytes          int64
	limit          int
	sessions       map[string]session
	actors         map[key]actor
	imported       map[key]string
	steps          map[string]step
	messages       []message
}

func (l *ledger) charge(n int) error {
	if l.StagedBytes += int64(n); l.StagedBytes > l.bytes {
		return &BudgetError{l.StagedBytes, l.bytes, "bytes"}
	}
	return l.ctx.Err()
}

// Read projects a complete snapshot, subject to both the file limits and
// the caller's remaining budget across all MiMo databases in this round.
func Read(ctx context.Context, path, root string, events int, remainingBytes int64) (Result, error) {
	var batch Batch
	snapshot, err := batch.Capture(ctx, path, root, remainingBytes)
	if err != nil {
		return Result{}, err
	}
	return snapshot.Project(events, remainingBytes)
}

// History supplies only compact evidence from previous successful rounds.
// No history lookup holds a lock on an external database.
type History interface {
	MiMoSessionDirectory(ctx context.Context, sourceID, sessionID string) (string, error)
	MiMoPriorEvidence(ctx context.Context, requests, sources []string) (map[string]model.MiMoPriorEvidence, error)
	MiMoDirectories(ctx context.Context, scope string, visit func(model.MiMoDirectoryObservation) error) error
	MiMoImportProofs(ctx context.Context, requests []string) (map[string][]model.MiMoImportProof, error)
	MiMoObservationSignature(ctx context.Context, request, source string) (string, error)
	MiMoPastSignatures(ctx context.Context, request, source string) ([]string, error)
}

type mirror struct {
	key
	signature string
}

// Batch gathers import evidence across files before replaying any workspace.
type Batch struct {
	History History
	imports map[mirror]bool
}

// Snapshot contains only projected fields, without a live source handle.
type Snapshot struct {
	batch *Batch
	data  *ledger
}

func (s *Snapshot) StagedBytes() int64 { return s.data.StagedBytes }

// Capture reads the main file and committed WAL exactly once. All files
// in the batch must be captured before the first Project call.
func (b *Batch) Capture(ctx context.Context, path, root string, remainingBytes int64) (*Snapshot, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := discovery.ValidateDatabasePath(path, root); err != nil {
		return nil, err
	}
	if err := acceptance.RecordPath("source_file_read", path, map[string]any{"agent": model.MiMo.String()}); err != nil {
		return nil, err
	}
	l := ledger{
		ctx: ctx, bytes: min(remainingBytes, MaxFileBytes),
		sessions: map[string]session{}, actors: map[key]actor{}, imported: map[key]string{}, steps: map[string]step{},
	}
	opts := sqliteengine.FreezeOptions{ExactPath: true, AllowLiveWAL: true, Stats: &l.Capture}
	err := sqliteengine.WithProtectedSnapshot(ctx, path, opts, func(s *sqliteengine.Snapshot, info sqliteengine.ProtectedSnapshotInfo) error {
		l.path, l.identity, l.SizeBytes = info.Key, info.FileIdentity, info.SizeBytes
		if l.identity == "" {
			l.identity = "path:" + l.path
		}
		return l.load(s)
	})
	if err != nil {
		return nil, err
	}
	if err := b.includeImports(&l); err != nil {
		return nil, err
	}
	return &Snapshot{batch: b, data: &l}, nil
}

// Project consumes this snapshot once, with the space reserved for other
// files already deducted from the available budget.
func (s *Snapshot) Project(events int, remainingBytes int64) (Result, error) {
	l := s.data
	s.data = nil
	l.limit = min(events, MaxFileEvents)
	l.bytes = min(remainingBytes, MaxFileBytes)
	if err := l.charge(0); err != nil {
		return Result{}, err
	}
	if err := l.resolve(s.batch); err != nil {
		return Result{}, err
	}
	h := sha256.New()
	for _, events := range [][]model.UsageEvent{l.Events, l.Imported, l.Deferred} {
		for i := range events {
			if err := l.ctx.Err(); err != nil {
				return Result{}, err
			}
			if err := json.MarshalWrite(h, &events[i]); err != nil {
				return Result{}, err
			}
		}
	}
	fmt.Fprint(h, l.Stats, l.Pending, l.Forks, l.Unverified, l.MaxMode, l.MissingModels, l.MissingDirs, l.ZeroFailures, l.UsageIssues)
	digest := hex.EncodeToString(h.Sum(nil))
	l.ContentSHA256 = &digest
	return l.Result, nil
}

func text(r *sqlite3.Stmt, i int) string {
	if r.ColumnType(i) != sqlite3.TEXT || len(r.ColumnRawText(i)) > maxText {
		return ""
	}
	v := r.ColumnText(i)
	if !utf8.ValidString(v) || strings.ContainsRune(v, 0) || strings.TrimSpace(v) == "" {
		return ""
	}
	return v
}

func timestamp(r *sqlite3.Stmt, i int) int64 {
	if r.ColumnType(i) != sqlite3.INTEGER {
		return 0
	}
	n := r.ColumnInt64(i)
	if n < 1 || time.UnixMilli(n).UTC().Year() > 9999 {
		return 0
	}
	return n
}

// Only fixed, ordinary tables and stored columns may participate.
func columns(s *sqliteengine.Snapshot, name string, required string, pk bool) (map[string]bool, error) {
	var kind string
	if err := s.ForEachRow("PRAGMA main.table_list('"+name+"')", nil, func(r *sqlite3.Stmt) error { kind = r.ColumnText(2); return nil }); err != nil {
		return nil, err
	}
	if kind == "" {
		return nil, nil
	}
	if kind != "table" {
		return nil, ErrSchema
	}
	cols := map[string]bool{}
	keys := 0
	err := s.ForEachRow("PRAGMA main.table_xinfo('"+name+"')", nil, func(r *sqlite3.Stmt) error {
		k := strings.ToLower(r.ColumnText(1))
		cols[k] = r.ColumnInt64(6) == 0
		if r.ColumnInt64(5) > 0 {
			keys++
			if pk && k != "id" {
				return ErrSchema
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if pk && keys != 1 {
		return nil, ErrSchema
	}
	for _, k := range strings.Fields(required) {
		if !cols[k] {
			return nil, ErrSchema
		}
	}
	return cols, nil
}

// octet_length on a stored TEXT column lets SQLite check the size from
// the record header before materializing an oversized payload.
func boundedJSON(column string) string {
	return fmt.Sprintf("CASE WHEN octet_length(%[1]s) <= %[2]d THEN %[1]s END, octet_length(%[1]s)", column, maxRow)
}

func (l *ledger) load(s *sqliteengine.Snapshot) error {
	cols, err := columns(s, "message", "id session_id time_created data", true)
	if err != nil || cols == nil {
		return errors.Join(err, ErrSchema)
	}
	sess, err := columns(s, "session", "id directory time_created", true)
	if err != nil || sess == nil {
		return errors.Join(err, ErrSchema)
	}
	part, err := columns(s, "part", "id session_id message_id data", true)
	if err != nil || part == nil {
		return errors.Join(err, ErrSchema)
	}
	if err = s.ForEachRow("SELECT id,directory,time_created FROM main.session", nil, func(r *sqlite3.Stmt) error {
		id, dir := text(r, 0), text(r, 1)
		if id == "" {
			return ErrSchema
		}
		l.sessions[id] = session{dir, timestamp(r, 2)}
		return l.charge(160 + len(id) + len(dir))
	}); err != nil {
		return err
	}
	actors, err := columns(s, "actor_registry", "session_id actor_id parent_actor_id time_created", false)
	if err != nil {
		return err
	}
	if actors != nil {
		err = s.ForEachRow("SELECT session_id,actor_id,parent_actor_id,time_created FROM main.actor_registry", nil, func(r *sqlite3.Stmt) error {
			k := key{text(r, 0), text(r, 1)}
			parent := text(r, 2)
			if _, ok := l.actors[k]; ok {
				return ErrSchema
			}
			l.actors[k] = actor{parent, timestamp(r, 3)}
			return l.charge(160 + len(k.id) + len(k.session) + len(parent))
		})
		if err != nil {
			return err
		}
	}
	for _, name := range []string{"external_import", "claude_import"} {
		imp, err := columns(s, name, "session_id message_ids", false)
		if err != nil {
			return err
		}
		if imp == nil {
			continue
		}
		provider := "'cc'"
		if name == "external_import" {
			if !imp["source"] {
				return ErrSchema
			}
			provider = "source"
		}
		if err = s.ForEachRow("SELECT session_id,"+boundedJSON("message_ids")+","+provider+" FROM main."+name, nil, func(r *sqlite3.Stmt) error {
			if n := r.ColumnInt64(2); n > maxRow {
				return &BudgetError{n, maxRow, "row_bytes"}
			}
			switch text(r, 3) {
			case "cc", "codex", "opencode":
			default:
				return ErrSchema
			}
			sid := text(r, 0)
			if sid == "" || r.ColumnType(1) != sqlite3.TEXT {
				return ErrSchema
			}
			return l.importIDs(sid, r.ColumnRawText(1))
		}); err != nil {
			return err
		}
	}
	if err = s.ForEachRow("SELECT session_id,message_id,"+boundedJSON("data")+",id FROM main.part", nil, l.part); err != nil {
		return err
	}
	agent, updated := "'main'", "NULL"
	if cols["agent_id"] {
		agent = "agent_id"
	}
	if cols["time_updated"] {
		updated = "time_updated"
	}
	return s.ForEachRow("SELECT session_id,id,"+agent+",time_created,"+updated+","+boundedJSON("data")+" FROM main.message", nil, l.message)
}

// Charge each ID before decoding the next. Materializing a whole []string
// would let a single large import list exceed the staging budget.
func (l *ledger) importIDs(sid string, raw []byte) error {
	d := jsontext.NewDecoder(bytes.NewReader(raw))
	if token, err := d.ReadToken(); err != nil || token.Kind() != '[' || d.PeekKind() == ']' {
		return ErrSchema
	}
	for {
		token, err := d.ReadToken()
		if err != nil {
			return ErrSchema
		}
		if token.Kind() == ']' {
			if _, err := d.ReadToken(); err != io.EOF {
				return ErrSchema
			}
			return nil
		}
		if token.Kind() != '"' {
			return ErrSchema
		}
		id := token.String()
		if len(id) > maxText || strings.TrimSpace(id) == "" || strings.ContainsRune(id, 0) {
			return ErrSchema
		}
		if err := l.charge(192 + len(id) + len(sid)); err != nil {
			return err
		}
		l.imported[key{sid, id}] = ""
	}
}

func (l *ledger) part(r *sqlite3.Stmt) error {
	l.Parts++
	if err := l.ctx.Err(); err != nil {
		return err
	}
	var p struct {
		Type   string         `json:"type"`
		Tokens jsontext.Value `json:"tokens"`
	}
	if n := r.ColumnInt64(3); n > maxRow {
		return &BudgetError{n, maxRow, "row_bytes"}
	}
	// A decoder can populate both fields before reporting a malformed
	// suffix or duplicate key. Such a projection cannot confirm a request.
	malformed := r.ColumnType(2) != sqlite3.TEXT || json.Unmarshal(r.ColumnRawText(2), &p) != nil || p.Type == ""
	if malformed {
		l.Stats.BadLines++
	} else if p.Type != "step-finish" {
		return nil
	}
	k := key{text(r, 0), text(r, 1)}
	if k.id == "" || k.session == "" {
		l.Stats.BadLines++
		if k.id == "" {
			return nil
		}
		// message.id is the primary key. Keep a damaged session link
		// so a matching message is held rather than admitted unverified.
	}
	u, issue := parseUsage(p.Tokens)
	_, exists := l.steps[k.id]
	l.steps[k.id] = step{session: k.session, value: u, invalid: malformed || issue != validUsage || text(r, 4) == "", multiple: exists}
	return l.charge(160 + len(k.session) + len(k.id))
}
