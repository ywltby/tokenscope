package mimo

import (
	"cmp"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ncruces/go-sqlite3"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/source/projectpath"
)

type message struct {
	key
	agent, model, cwd, parent                    string
	created, updated                             int64
	usage                                        usage
	issue                                        usageIssue
	failed, maxMode, user                        bool
	excluded, directoryOnly, rollback, needsStep bool
}

func (m message) stepConflict(st step, has bool) bool {
	if !has {
		return m.needsStep
	}
	return m.issue != validUsage || st.session != m.session || st.invalid || st.multiple || st.value != m.usage
}

// Never materialize an error payload just to distinguish a failed zero.
type errorFlag bool

func (flag *errorFlag) UnmarshalJSONFrom(d *jsontext.Decoder) error {
	*flag = d.PeekKind() != 'n'
	return d.SkipValue()
}

// Optional metadata cannot invalidate an otherwise verifiable usage record.
func optionalString(raw jsontext.Value) string {
	var s string
	if json.Unmarshal(raw, &s) != nil || strings.ContainsRune(s, 0) || strings.TrimSpace(s) == "" {
		return ""
	}
	return s
}

func (l *ledger) message(r *sqlite3.Stmt) error {
	if err := l.ctx.Err(); err != nil {
		return err
	}
	l.Stats.LinesSeen++
	var row struct {
		Role   string         `json:"role"`
		Parent jsontext.Value `json:"parentID"`
		Model  jsontext.Value `json:"modelID"`
		Path   jsontext.Value `json:"path"`
		Tokens jsontext.Value `json:"tokens"`
		Agent  jsontext.Value `json:"agent"`
		Error  errorFlag      `json:"error"`
	}
	if n := r.ColumnInt64(6); n > maxRow {
		return &BudgetError{n, maxRow, "row_bytes"}
	}
	if r.ColumnType(5) != sqlite3.TEXT || json.Unmarshal(r.ColumnRawText(5), &row) != nil || row.Role == "" {
		l.Stats.BadLines++
		return nil
	}
	if row.Role != "assistant" && row.Role != "user" {
		return nil
	}
	m := message{key: key{text(r, 0), text(r, 1)}, agent: text(r, 2), created: timestamp(r, 3), updated: timestamp(r, 4)}
	if m.session == "" || m.id == "" || m.created == 0 {
		l.Stats.BadLines++
		return nil
	}
	if row.Role == "user" {
		if err := l.charge(256 + len(m.id) + len(m.session)); err != nil {
			return err
		}
		l.messages = append(l.messages, message{key: m.key, created: m.created, user: true})
		return nil
	}
	m.parent = optionalString(row.Parent)
	m.maxMode = optionalString(row.Agent) == "max"
	m.model = optionalString(row.Model)
	var path struct {
		CWD string `json:"cwd"`
	}
	if json.Unmarshal(row.Path, &path) == nil {
		m.cwd, _ = projectpath.Normalize(path.CWD)
	}
	m.failed = bool(row.Error)
	m.usage, m.issue = parseUsage(row.Tokens)
	if err := l.charge(384 + len(m.id) + len(m.session) + len(m.agent) + len(m.parent) + len(m.model) + len(m.cwd)); err != nil {
		return err
	}
	l.messages = append(l.messages, m)
	return nil
}

// ID time is only a clue for a copied prefix, never an event timestamp.
func copiedTime(id string, created, sessionStart int64) bool {
	if sessionStart <= 0 || created >= sessionStart || len(id) != 30 || !strings.HasPrefix(id, "msg_g") {
		return false
	}
	for _, c := range id[21:] {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9') {
			return false
		}
	}
	n, err := strconv.ParseUint(id[5:21], 16, 64)
	return err == nil && int64(n>>12) >= sessionStart
}

func messageOrder(a, b message) int {
	return cmp.Or(strings.Compare(a.session, b.session), cmp.Compare(a.created, b.created), strings.Compare(a.id, b.id))
}

func (l *ledger) resolve(batch *Batch) error {
	// All snapshots have now contributed their import evidence.
	for i, m := range l.messages {
		if !m.user && !m.excluded && m.issue == validUsage && len(batch.imports) > 0 && batch.imports[mirror{m.key, m.signature()}] {
			l.messages[i].excluded = true
		}
	}
	slices.SortFunc(l.messages, messageOrder)
	forks, err := l.forkPrefixes()
	if err != nil {
		return err
	}
	if err := l.restoreDirectories(batch); err != nil {
		return err
	}
	var sessionID string
	var states map[string][]observation
	var prefix bool
	for _, m := range l.messages {
		if err := l.ctx.Err(); err != nil {
			return err
		}
		if sessionID != m.session {
			sessionID = m.session
			if err := l.sessionDirectory(sessionID, batch.History); err != nil {
				return err
			}
			states = map[string][]observation{}
			prefix = true
		}
		if m.user {
			continue
		}
		if m.directoryOnly {
			l.observeDirectory(m, states)
			continue
		}
		st, has := l.steps[m.id]
		delete(l.steps, m.id)
		if m.excluded {
			continue
		}
		if m.rollback {
			reason := "rollback"
			if has && m.stepConflict(st, has) {
				// Ignore the regressed payload, but do not let removal of a
				// conflicting end step later authorize an unverified change.
				reason = "step"
				l.Pending++
			}
			if err := l.deferMessage(m.key, reason); err != nil {
				return err
			}
			continue
		}
		if prefix && (m.created > 0 && copiedTime(m.id, m.created, l.sessions[m.session].created) || forks[m.key]) {
			l.Forks++
			if err := l.deferMessage(m.key, "fork"); err != nil {
				return err
			}
			continue
		}
		prefix = false
		if m.issue != validUsage {
			l.UsageIssues[m.issue]++
			if has {
				l.Pending++
				if err := l.deferMessage(m.key, "step"); err != nil {
					return err
				}
			}
			l.Stats.BadLines++
			continue
		}
		if m.stepConflict(st, has) {
			l.Pending++
			if err := l.deferMessage(m.key, "step"); err != nil {
				return err
			}
			continue
		}
		v, evidence := l.observeDirectory(m, states)
		if m.usage == (usage{}) {
			l.Stats.SkippedZeroUsage++
			if m.cwd != "" && m.agent != "" && !strings.HasPrefix(l.identity, "path:") {
				if err := l.reserveEvent(); err != nil {
					return err
				}
				if err := l.charge(760 + len(m.cwd)); err != nil {
					return err
				}
				e := model.UsageEvent{Agent: model.MiMo, SourcePath: l.path, MiMoSource: l.identity, SessionID: m.session, RecordID: m.id,
					Model: model.UnknownModel, MiMoZeroDirectory: true, EventCWD: &m.cwd, TS: time.UnixMilli(m.created).UTC(),
					MiMoSessionDirectory: l.sessions[m.session].directory, MiMoSignature: m.signature(), MiMoUpdated: m.updated}
				l.setWorkspace(&e, m)
				l.Deferred = append(l.Deferred, e)
			}
			if m.failed {
				l.ZeroFailures++
			}
			continue
		}
		if !has {
			l.Unverified++
		}
		if m.maxMode {
			l.MaxMode++
		}
		t := m.usage.counts()
		e := model.UsageEvent{
			Agent: model.MiMo, SourcePath: l.path, MiMoSource: l.identity, MiMoUpdated: m.updated,
			MiMoSessionDirectory: l.sessions[m.session].directory,
			MiMoStepVerified:     has, MiMoSignature: m.signature(), MiMoUsageSignature: m.usage.signature(),
			TS:        time.UnixMilli(m.created).UTC(),
			SessionID: m.session, RecordID: m.id, Model: m.model, Project: model.UnknownProject,
			InputTokens: t.Input, OutputTokens: t.Output, CacheReadTokens: t.CacheRead, CacheWriteTokens: t.CacheWrite,
		}
		l.setWorkspace(&e, m)
		if m.model == "" {
			e.ModelMissing = true
			e.Model = model.UnknownModel
			l.MissingModels++
		}
		v.assign(&e, evidence)
		if e.EventCWD == nil {
			l.MissingDirs++
		}
		if e.ValidateBuckets() != nil {
			l.Stats.BadLines++
			continue
		}
		if err := l.reserveEvent(); err != nil {
			return err
		}
		if err := l.charge(600 + len(e.MiMoUsageSignature) + len(e.MiMoDirectoryScope) + len(e.Project) + len(v.initial)); err != nil {
			return err
		}
		l.Events = append(l.Events, e)
	}
	for id, st := range l.steps {
		if st.session == "" {
			continue // malformed, with no valid identity to persist
		}
		k := key{st.session, id}
		if _, ok := l.imported[k]; ok {
			continue
		}
		l.Pending++
		if err := l.deferMessage(k, "step"); err != nil {
			return err
		}
	}
	l.Stats.Events = uint64(len(l.Events))
	for k, signature := range l.imported {
		if err := l.reserveEvent(); err != nil {
			return err
		}
		if err := l.charge(512); err != nil {
			return err
		}
		l.Imported = append(l.Imported, model.UsageEvent{
			Agent: model.MiMo, MiMoImported: true, MiMoSignature: signature, SourcePath: l.path, MiMoSource: l.identity,
			SessionID: k.session, RecordID: k.id, Model: model.UnknownModel,
		})
	}
	for _, markers := range [][]model.UsageEvent{l.Imported, l.Deferred} {
		slices.SortFunc(markers, func(a, b model.UsageEvent) int {
			return cmp.Or(strings.Compare(a.SessionID, b.SessionID), strings.Compare(a.RecordID, b.RecordID))
		})
	}
	return l.workspaceContexts()
}
