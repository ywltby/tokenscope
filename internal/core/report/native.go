package report

import (
	"cmp"
	"slices"
	"strings"

	"github.com/ywltby/tokenscope/internal/core/dedupe"
	"github.com/ywltby/tokenscope/internal/core/history"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/modelid"
)

type nativeBatch struct {
	Writes        []history.EventWrite
	Retractions   []history.EventRetraction
	Dropped       []dedupe.DropCount
	Rejected      map[model.AgentKind]uint64
	rejectedFiles map[rejectedFile]bool
}

type rejectedFile struct {
	app  model.AgentKind
	path string
}

func validateBeforeDedupe(app model.AgentKind) bool {
	switch app {
	case model.ClaudeCode, model.Codex, model.WorkBuddy, model.WorkBuddyAI, model.AntigravityCLI, model.AntigravityIDE, model.CodeBuddyCLI, model.DeepSeekHarness, model.MiMo, model.Qoder, model.QoderCN, model.OpenCode:
		return true
	}
	return false
}

func (b *nativeBatch) reject(e model.UsageEvent) {
	b.Rejected[e.Agent]++
	if e.Agent != model.ZCode && !validateBeforeDedupe(e.Agent) {
		return
	}
	if b.rejectedFiles == nil {
		b.rejectedFiles = make(map[rejectedFile]bool)
	}
	b.rejectedFiles[rejectedFile{e.Agent, strings.ToLower(e.SourcePath)}] = true
}

// Rejecting an observation must not make its diagnostics disappear on
// the next scan. Preserve the registration but never cache it as complete.
func (b nativeBatch) retryRejected(files []history.SourceFileRecord) bool {
	if len(b.rejectedFiles) == 0 {
		return false
	}
	for i, rec := range files {
		if b.rejectedFiles[rejectedFile{rec.Key.App, rec.Key.Path}] {
			files[i].Fingerprint = ""
			files[i].AntigravityIDEGroups = nil
		}
	}
	return true
}

// A bad candidate must not suppress a valid observation of the same request.
// Copy the slice only on the exceptional path. Neither input nor the ranking
// for valid events changes.
func (b *nativeBatch) writableCandidates(input []model.UsageEvent) []model.UsageEvent {
	var valid []model.UsageEvent
	for i, e := range input {
		if validateBeforeDedupe(e.Agent) && history.ValidateEventWrite(nativeWrite(e)) != nil {
			if valid == nil {
				valid = make([]model.UsageEvent, i, len(input)-1)
				copy(valid, input[:i])
			}
			b.reject(e)
		} else if valid != nil {
			valid = append(valid, e)
		}
	}
	if valid == nil {
		return input
	}
	return valid
}

func buildNativeBatch(input []model.UsageEvent) nativeBatch {
	return buildNativeBatchWithModels(input, nil)
}

func buildNativeBatchWithModels(input []model.UsageEvent, projection func(model.UsageEvent) (string, bool)) nativeBatch {
	out := nativeBatch{Rejected: make(map[model.AgentKind]uint64)}
	valid := out.writableCandidates(input)
	result := dedupe.Events(valid)
	type eventAndCopies struct {
		event         model.UsageEvent
		copies        []model.UsageEvent
		databaseOrder int
	}
	pending := make([]eventAndCopies, len(result.Events), len(result.Events)+len(result.AntigravityObservations))
	for i, e := range result.Events {
		pending[i].event = e
		if e.Agent == model.ZCode || e.Agent == model.MiMo || e.Agent == model.OpenCode {
			// Discovery supplies database observations in source preference order.
			pending[i].databaseOrder = i + 1
		}
	}
	for _, c := range result.Copies {
		pending[c.KeptIndex].copies = append(pending[c.KeptIndex].copies, c.Event)
	}
	for _, e := range result.DSHObservations {
		pending = append(pending, eventAndCopies{event: e})
	}
	for _, e := range result.AntigravityObservations {
		pending = append(pending, eventAndCopies{event: e})
	}
	var claudeReads map[[2]string][]model.UsageEvent
	if len(result.ClaudeObservations) > 0 {
		claudeReads = make(map[[2]string][]model.UsageEvent)
		for _, e := range result.ClaudeObservations {
			key := [2]string{e.SessionID, e.RecordID}
			claudeReads[key] = append(claudeReads[key], e)
		}
	}
	var codeBuddyObservations map[[2]string][]model.UsageEvent
	type workBuddyKey struct {
		app             model.AgentKind
		session, record string
	}
	type workBuddyHistory struct {
		proof []model.UsageEvent
		paths []string
	}
	workBuddyReads := make(map[workBuddyKey]workBuddyHistory)
	for _, i := range result.WorkBuddyEarlier {
		e := valid[i]
		k := workBuddyKey{e.Agent, e.SessionID, e.RecordID}
		earlier := workBuddyReads[k]
		if e.HasFingerprintSeparator() {
			earlier.proof = append(earlier.proof, e)
		} else if n := len(earlier.paths); n == 0 || earlier.paths[n-1] != e.SourcePath {
			earlier.paths = append(earlier.paths, e.SourcePath)
		}
		workBuddyReads[k] = earlier
	}
	if len(result.CodeBuddyObservations) > 0 {
		codeBuddyObservations = make(map[[2]string][]model.UsageEvent)
		for _, e := range result.CodeBuddyObservations {
			k := [2]string{e.SessionID, e.RecordID}
			codeBuddyObservations[k] = append(codeBuddyObservations[k], e)
		}
	}
	slices.SortStableFunc(pending, func(a, b eventAndCopies) int {
		if order := cmp.Compare(a.databaseOrder, b.databaseOrder); order != 0 {
			return order
		}
		if order := a.event.TS.Compare(b.event.TS); order != 0 {
			return order
		}
		if order := strings.Compare(a.event.SessionID, b.event.SessionID); order != 0 {
			return order
		}
		if order := strings.Compare(a.event.SourcePath, b.event.SourcePath); order != 0 {
			return order
		}
		if a.event.Line < b.event.Line {
			return -1
		}
		if a.event.Line > b.event.Line {
			return 1
		}
		return 0
	})
	out.Dropped = result.Dropped
	out.Writes = make([]history.EventWrite, 0, len(pending))
	for _, item := range pending {
		w := nativeWrite(item.event)
		if w.App == model.WorkBuddy || w.App == model.WorkBuddyAI {
			earlier := workBuddyReads[workBuddyKey{w.App, item.event.SessionID, item.event.RecordID}]
			w.WorkBuddyObservations, w.WorkBuddyRetryPaths = earlier.proof, earlier.paths
		}
		if projection != nil && item.event.Agent == model.AntigravityCLI && item.event.Agent.IsUnknownModel(item.event.Model) {
			if name, ok := projection(item.event); ok {
				// Source identity and ties came from the original transcript.
				w.ModelRaw, w.ModelIdentity = name, modelid.IdentityKey(name)
			}
		}
		if w.App == model.ClaudeCode {
			for _, e := range claudeReads[[2]string{item.event.SessionID, item.event.RecordID}] {
				w.ClaudeObservations = append(w.ClaudeObservations, nativeWrite(e))
			}
		}
		for _, copy := range item.copies {
			w.ClaudeObservations = append(w.ClaudeObservations, nativeWrite(copy))
			for _, e := range claudeReads[[2]string{copy.SessionID, copy.RecordID}] {
				w.ClaudeObservations = append(w.ClaudeObservations, nativeWrite(e))
			}
			addNativeIdentity(&w, copy)
			addCopyIdentity(&w, copy)
			key := copy.NativeSourceKey()
			if !slices.ContainsFunc(w.Origins, func(o history.EventOrigin) bool { return o.Kind == "native_file" && o.Key == key }) {
				w.Origins = append(w.Origins, nativeOrigin(copy.Agent, key))
			}
		}
		if w.App == model.CodeBuddyCLI {
			for _, e := range codeBuddyObservations[[2]string{item.event.SessionID, item.event.RecordID}] {
				w.CodeBuddyObservations = append(w.CodeBuddyObservations, nativeWrite(e))
			}
		}
		if err := history.ValidateEventWrite(w); err != nil {
			out.reject(item.event)
			continue
		}
		if w.App == model.DeepSeekHarness && w.Tokens == (model.TokenCounts{}) {
			if !w.DSHAddOnly {
				a := w.Aliases[0]
				order := item.event.DSHOrder()
				out.Retractions = append(out.Retractions, history.EventRetraction{App: w.App, StrongID: a.Value, Scheme: a.Scheme, Rank: order.Rank, TS: w.TS, SourceFile: w.SourceFile, EventKey: w.EventKey})
			}
			continue
		}
		out.Writes = append(out.Writes, w)
	}
	return out
}

func nativeWrite(e model.UsageEvent) history.EventWrite {
	if e.Agent == model.MiMo || e.Agent == model.ZCode || e.Agent == model.DeepSeekHarness || e.Agent == model.OpenCode {
		// The adapter already froze the canonical path. Never probe it again
		// while preparing a row from that immutable snapshot.
		e.SourcePath = strings.ToLower(e.SourcePath)
	}
	key := e.NativeSourceKey()
	w := history.EventWrite{
		EventKey: key, App: e.Agent, TS: e.TS, ObservedAt: e.TS, ModelRaw: e.Model, ModelIdentity: modelid.IdentityKey(e.Model),
		SessionID: nonEmpty(e.SessionID), RecordID: nonEmpty(e.RecordID), ProjectKey: nonEmpty(e.Project),
		SessionInitialCWD: e.SessionInitialCWD, EventCWD: e.EventCWD, Tokens: e.TokenCounts(), Precedence: history.NativeLog,
		Origins:         []history.EventOrigin{nativeOrigin(e.Agent, key)},
		RequestSettings: e.RequestSettings,
	}
	if e.Agent == model.MiMo {
		w.SourceFile, w.MiMoSource, w.SourceUpdatedMS = e.SourcePath, e.MiMoSource, e.MiMoUpdated
		w.ModelMissing, w.CWDEvidence, w.MiMoImported = e.ModelMissing, e.CWDEvidence, e.MiMoImported
		w.MiMoSignature, w.MiMoPending, w.MiMoStepVerified = e.MiMoSignature, e.MiMoPending, e.MiMoStepVerified
		w.MiMoUsageSignature = e.MiMoUsageSignature
		w.MiMoSessionDirectory = e.MiMoSessionDirectory
		w.MiMoDirectoryScope = e.MiMoDirectoryScope
		w.MiMoWorkspace = e.MiMoWorkspace
		w.MiMoPendingReason, w.MiMoZeroDirectory = e.MiMoPendingReason, e.MiMoZeroDirectory
		w.MiMoCWDSource = e.MiMoCWDSource
		w.MiMoRootSource = e.MiMoRootSource
		w.ModelIdentity = modelid.MiMoIdentity(e.Model, e.ModelMissing)
	} else if e.Agent == model.DeepSeekHarness {
		w.SourceFile = e.SourcePath
		w.DSHAddOnly = e.DSHAddOnly
	} else if e.Agent == model.AntigravityCLI {
		w.SourceFile = normalizePathKey(e.SourcePath)
	} else if e.Agent == model.AntigravityIDE {
		w.SourceFile = e.SourcePath
		w.ModelMissing = e.ModelMissing
	} else if e.Agent == model.OpenCode {
		w.SourceFile, w.SourceUpdatedMS, w.ModelMissing = e.SourcePath, e.OpenCodeUpdatedMS, e.ModelMissing
		w.ModelIdentity = modelid.MiMoIdentity(e.Model, e.ModelMissing)
	} else if e.Agent == model.ZCode {
		w.SourceFile = e.SourcePath
		if e.ZCodeSessionPresent && e.SessionID == "" {
			empty := ""
			w.SessionID = &empty
		}
	} else if e.Agent == model.Qoder || e.Agent == model.QoderCN {
		w.SourceFile = e.SourcePath
		w.ModelMissing = e.ModelMissing
		w.SourceUpdatedMS = e.QoderRevision
		w.ObservedRequests = e.ObservedRequests
		w.RequestUsage = e.SessionUsage.Encode()
		if e.Agent.HasModelLabel(e.Model, e.ModelMissing) {
			w.ModelIdentity = modelid.RouteKey(e.Model)
		}
	}
	if (e.Agent == model.OpenCode || e.Agent == model.MiMo || e.Agent == model.AntigravityCLI || e.Agent == model.AntigravityIDE || e.Agent == model.ZCode || e.Agent == model.DeepSeekHarness || e.Agent == model.Qoder || e.Agent == model.QoderCN) && e.Project == model.UnknownProject {
		w.ProjectKey = nil
	}
	strong := addNativeIdentity(&w, e)
	if e.Agent == model.Codex && !strong && e.SessionID != "" && e.Model != "" {
		weak := model.CodexUsageAlias(e.SessionID, e.Model, w.Tokens)
		addAlias(&w, e.Agent, "codex-usage", weak)
	}
	addCopyIdentity(&w, e)
	if e.CodexLegacyOrigin != nil && *e.CodexLegacyOrigin != key {
		w.Origins = append(w.Origins, nativeOrigin(e.Agent, *e.CodexLegacyOrigin))
	}
	return w
}

func nonEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func nativeOrigin(agent model.AgentKind, key string) history.EventOrigin {
	return history.EventOrigin{App: agent, Kind: "native_file", Key: key, ParserRevision: history.ParserRevision}
}

func addNativeIdentity(w *history.EventWrite, e model.UsageEvent) bool {
	scheme, value, ok := e.NativeIdentity()
	if ok {
		addAlias(w, e.Agent, scheme, value)
	}
	return ok
}

func addCopyIdentity(w *history.EventWrite, e model.UsageEvent) {
	if scheme, value, ok := e.CopyIdentity(); ok {
		addAlias(w, e.Agent, scheme, value)
	}
}

func addAlias(w *history.EventWrite, app model.AgentKind, scheme, value string) {
	// Distinct proven aliases with the same scheme belong to the same fact.
	// This matches the DB uniqueness tuple and preserves moved Claude copies.
	a := history.EventAlias{App: app, Scheme: scheme, Value: value}
	if !slices.Contains(w.Aliases, a) {
		w.Aliases = append(w.Aliases, a)
	}
}
