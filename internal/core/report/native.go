package report

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/ywltby/tokenscope/internal/core/dedupe"
	"github.com/ywltby/tokenscope/internal/core/history"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/modelid"
)

type nativeBatch struct {
	Writes   []history.EventWrite
	Dropped  []dedupe.DropCount
	Rejected map[model.AgentKind]uint64
}

func buildNativeBatch(input []model.UsageEvent) nativeBatch {
	return buildNativeBatchWithModels(input, nil)
}

func buildNativeBatchWithModels(input []model.UsageEvent, projection func(model.UsageEvent) (string, bool)) nativeBatch {
	result := dedupe.Events(input)
	type eventAndCopies struct {
		event      model.UsageEvent
		copies     []model.UsageEvent
		zcodeOrder int
	}
	pending := make([]eventAndCopies, len(result.Events), len(result.Events)+len(result.AntigravityObservations))
	for i, e := range result.Events {
		pending[i].event = e
		if e.Agent == model.ZCode {
			// Discovery supplies ZCode observations in source preference order.
			pending[i].zcodeOrder = i + 1
		}
	}
	for _, c := range result.Copies {
		pending[c.KeptIndex].copies = append(pending[c.KeptIndex].copies, c.Event)
	}
	for _, e := range result.AntigravityObservations {
		pending = append(pending, eventAndCopies{event: e})
	}
	var codeBuddyObservations map[[2]string][]model.UsageEvent
	if len(result.CodeBuddyObservations) > 0 {
		codeBuddyObservations = make(map[[2]string][]model.UsageEvent)
		for _, e := range result.CodeBuddyObservations {
			k := [2]string{e.SessionID, e.RecordID}
			codeBuddyObservations[k] = append(codeBuddyObservations[k], e)
		}
	}
	slices.SortStableFunc(pending, func(a, b eventAndCopies) int {
		if order := cmp.Compare(a.zcodeOrder, b.zcodeOrder); order != 0 {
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
	out := nativeBatch{Dropped: result.Dropped, Writes: make([]history.EventWrite, 0, len(pending)), Rejected: make(map[model.AgentKind]uint64)}
	for _, item := range pending {
		w := nativeWrite(item.event)
		if projection != nil && item.event.Agent == model.AntigravityCLI && item.event.Agent.IsUnknownModel(item.event.Model) {
			if name, ok := projection(item.event); ok {
				// Source identity and ties came from the original transcript.
				w.ModelRaw, w.ModelIdentity = name, modelid.IdentityKey(name)
			}
		}
		for _, copy := range item.copies {
			addNativeIdentity(&w, copy)
			addCopyIdentity(&w, copy)
			key := copy.NativeSourceKey()
			if !slices.ContainsFunc(w.Origins, func(o history.EventOrigin) bool { return o.Kind == "native_file" && o.Key == key }) {
				w.Origins = append(w.Origins, nativeOrigin(copy.Agent, key))
			}
		}
		if w.App == model.CodeBuddyCLI {
			for _, e := range codeBuddyObservations[[2]string{item.event.SessionID, item.event.RecordID}] {
				observation := nativeWrite(e)
				if err := history.ValidateEventWrite(observation); err != nil {
					out.Rejected[w.App]++
					continue
				}
				w.CodeBuddyObservations = append(w.CodeBuddyObservations, observation)
			}
		}
		if err := history.ValidateEventWrite(w); err != nil {
			out.Rejected[w.App]++
			continue
		}
		out.Writes = append(out.Writes, w)
	}
	return out
}

func nativeWrite(e model.UsageEvent) history.EventWrite {
	if e.Agent == model.ZCode {
		// The adapter already froze the canonical path. Never probe it again
		// while preparing a row from that immutable snapshot.
		e.SourcePath = strings.ToLower(e.SourcePath)
	}
	key := e.NativeSourceKey()
	w := history.EventWrite{
		EventKey: key, App: e.Agent, TS: e.TS, ObservedAt: e.TS, ModelRaw: e.Model, ModelIdentity: modelid.IdentityKey(e.Model),
		SessionID: nonEmpty(e.SessionID), RecordID: nonEmpty(e.RecordID), ProjectKey: nonEmpty(e.Project),
		SessionInitialCWD: e.SessionInitialCWD, EventCWD: e.EventCWD, Tokens: e.TokenCounts(), Precedence: history.NativeLog,
		Origins: []history.EventOrigin{nativeOrigin(e.Agent, key)},
	}
	if e.Agent == model.AntigravityCLI {
		w.SourceFile = normalizePathKey(e.SourcePath)
	} else if e.Agent == model.ZCode {
		w.SourceFile = e.SourcePath
	}
	if (e.Agent == model.AntigravityCLI || e.Agent == model.ZCode) && e.Project == model.UnknownProject {
		w.ProjectKey = nil
	}
	strong := addNativeIdentity(&w, e)
	if e.Agent == model.Codex && !strong && e.SessionID != "" && e.Model != "" {
		weak := fmt.Sprintf("%s|%s|%d|%d|%d|%d", e.SessionID, e.Model, e.InputTokens, e.OutputTokens, e.CacheWriteTokens, e.CacheReadTokens)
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
