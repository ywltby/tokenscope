package mimo

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/source/projectpath"
)

type scope struct {
	paths     projectpath.ProjectRootTracker
	initial   string
	observed  *model.MiMoDirectorySource
	root      *model.MiMoProjectSource
	inherited bool
}

func (v scope) assign(e *model.UsageEvent, evidence string) {
	root, ok := v.paths.Root()
	if !ok {
		e.CWDEvidence = "unknown"
		return
	}
	cwd, _ := v.paths.CWD()
	e.Project = root
	e.EventCWD = &cwd
	e.SessionInitialCWD = &v.initial
	e.CWDEvidence = evidence
	e.MiMoRootSource = v.root
	if evidence != "direct" {
		e.MiMoCWDSource = v.observed
	}
}

// A changed parent can affect a child whose last request was pruned.
// Forward just the current snapshot's verified creation boundaries.
func (l *ledger) workspaceContexts() error {
	if len(l.actors) == 0 || strings.HasPrefix(l.identity, "path:") {
		return nil
	}
	contexts := make(map[string]*model.MiMoWorkspaceContext)
	for k := range l.actors {
		if err := l.ctx.Err(); err != nil {
			return err
		}
		a, ok := l.verifiedParent(k)
		if !ok {
			continue
		}
		if err := l.charge(320); err != nil {
			return err
		}
		c := contexts[k.session]
		if c == nil {
			c = &model.MiMoWorkspaceContext{Starts: make(map[string]model.MiMoActorStart)}
			contexts[k.session] = c
		}
		c.Starts[directoryScope(l.identity, k)] = model.MiMoActorStart{ParentScope: directoryScope(l.identity, key{k.session, a.parent}), CreatedMS: a.started}
	}
	for _, events := range [][]model.UsageEvent{l.Events, l.Imported, l.Deferred} {
		for i := range events {
			events[i].MiMoWorkspace = contexts[events[i].SessionID]
		}
	}
	return nil
}

// WorkspaceReplay reuses the adapter's directory rules when an earlier
// observation changes after the dependent messages have been pruned.
// Actor identifiers are represented only by their scoped digests.
type WorkspaceReplay struct {
	data      ledger
	sessionID string
	states    map[string][]observation
	starts    map[string]model.MiMoActorStart
	observed  map[string]scope // exact direct observations, before any subsequent switch
}

func NewWorkspaceReplay(id, dir string, starts map[string]model.MiMoActorStart) *WorkspaceReplay {
	return &WorkspaceReplay{sessionID: id, starts: starts,
		data:   ledger{sessions: map[string]session{id: {directory: dir}}},
		states: map[string][]observation{}, observed: map[string]scope{}}
}

// Observe consumes accepted observations in (creation time, record ID) order.
func (r *WorkspaceReplay) Observe(id, scopeID string, created int64, cwd, inheritedID, lostScope string, lostMS int64, lostID string) model.UsageEvent {
	if scopeID == "" {
		scopeID = "\x00" + id
	}
	if start, ok := r.starts[scopeID]; ok && start.CreatedMS <= created && len(r.states[scopeID]) == 0 {
		if v, ok := inheritedScope(r.states[start.ParentScope], start.CreatedMS); ok {
			r.states[scopeID] = []observation{{at: start.CreatedMS, state: v}}
		}
	}
	// Losing a parent project root need not invalidate the more recent
	// subdirectory that the child actually inherited at creation.
	if v, ok := r.observed[inheritedID]; ok && len(r.states[scopeID]) == 0 {
		v.initial, _ = v.paths.CWD()
		v.inherited = true
		r.states[scopeID] = []observation{{at: v.observed.CreatedMS, id: inheritedID, state: v}}
	}
	// An inherited observation may have depended on a different stream.
	// Use only evidence preceding the withdrawn message, never a later
	// switch. No parent relationships are needed in the history database.
	if lostScope != "" && lostScope != scopeID && len(r.states[scopeID]) == 0 {
		prior := r.states[lostScope]
		i, _ := slices.BinarySearchFunc(prior, lostMS, func(o observation, ms int64) int {
			if o.at != ms {
				return cmp.Compare(o.at, ms)
			}
			return strings.Compare(o.id, lostID)
		})
		if i > 0 {
			v := prior[i-1].state
			v.initial, _ = v.paths.CWD()
			v.inherited = true
			r.states[scopeID] = []observation{{at: lostMS, id: lostID, state: v}}
		}
	}
	v, evidence := r.data.observeDirectory(message{key: key{r.sessionID, id}, agent: scopeID, created: created, cwd: cwd}, r.states)
	if cwd != "" {
		r.observed[id] = v
	}
	var e model.UsageEvent
	v.assign(&e, evidence)
	return e
}

type observation struct {
	id    string
	at    int64
	state scope
}

// Ignore cyclic or disconnected parent chains.
func (l *ledger) verifiedParent(k key) (actor, bool) {
	a := l.actors[k]
	if k.id == "" || k.id == "main" || a.started <= 0 {
		return actor{}, false
	}
	id := a.parent
	for n := 0; n < 64 && id != "" && id != k.id; n++ {
		if id == "main" {
			return a, true
		}
		id = l.actors[key{k.session, id}].parent
	}
	return actor{}, false
}

func inheritedScope(parent []observation, started int64) (scope, bool) {
	i, _ := slices.BinarySearchFunc(parent, started, func(o observation, t int64) int { return cmp.Compare(o.at, t) })
	if i == 0 {
		return scope{}, false
	}
	v := parent[i-1].state
	// Keep the parent's project root, but use its cwd at creation as the
	// child's initial directory. Later switches must not cross streams.
	v.initial, _ = v.paths.CWD()
	v.inherited = true
	return v, true
}

func (l *ledger) initial(k key, at int64, history map[string][]observation) scope {
	if a, ok := l.verifiedParent(k); ok && a.started <= at {
		if v, ok := inheritedScope(history[a.parent], a.started); ok {
			return v
		}
	}
	var v scope
	if dir := l.sessions[k.session].directory; dir != "" {
		v.initial = dir
		v.paths.Observe(dir)
	}
	return v
}

// Restore the session's starting point before replay. Inferring it later
// from one request would split sibling directories and new observations.
func (l *ledger) sessionDirectory(id string, history History) error {
	s := l.sessions[id]
	s.directory, _ = projectpath.Normalize(s.directory)
	if s.directory == "" && history != nil && !strings.HasPrefix(l.identity, "path:") {
		saved, err := history.MiMoSessionDirectory(l.ctx, l.identity, id)
		if err != nil {
			return err
		}
		if saved != "" {
			if err := l.charge(160 + len(id) + len(saved)); err != nil {
				return err
			}
			s.directory, _ = projectpath.Normalize(saved)
		}
	}
	l.sessions[id] = s
	return nil
}

func (l *ledger) observeDirectory(m message, states map[string][]observation) (scope, string) {
	actor := m.agent
	if actor == "" {
		actor = "\x00" + m.id
	}
	prior := states[actor]
	var v scope
	if len(prior) == 0 {
		v = l.initial(key{m.session, actor}, m.created, states)
	} else {
		v = prior[len(prior)-1].state
	}
	evidence := "inherited"
	if v.observed != nil && !v.inherited {
		evidence = "previous"
	}
	if m.cwd != "" {
		before, _ := v.paths.Root()
		v.paths.Observe(m.cwd)
		if v.initial == "" {
			v.initial = m.cwd
		}
		basis := &model.MiMoDirectorySource{RecordID: m.id, CreatedMS: m.created}
		if root, _ := v.paths.Root(); root != before {
			v.root = &model.MiMoProjectSource{MiMoDirectorySource: *basis, Previous: v.observed}
		}
		v.observed, v.inherited = basis, false
		evidence = "direct"
	}
	states[actor] = append(prior, observation{m.id, m.created, v})
	return v, evidence
}

func (l *ledger) setWorkspace(e *model.UsageEvent, m message) {
	e.MiMoDirectoryScope = directoryScope(l.identity, key{m.session, m.agent})
}

// Index direct observations by the verified file, session and actor. The
// index stores only this digest, not the actor's identifier or parent chain.
func directoryScope(source string, actor key) string {
	if source == "" || strings.HasPrefix(source, "path:") || actor.id == "" {
		return ""
	}
	h := sha256.New()
	fmt.Fprintf(h, "%q/%q/%q", source, actor.session, actor.id)
	return hex.EncodeToString(h.Sum(nil))
}

// Restore pruned direct observations before tracking project roots. The
// surviving rows alone may show siblings with no trace of their common
// root. Historical context must neither enter fork matching nor become a
// second request. Current messages and explicit imports always take priority.
func (l *ledger) restoreDirectories(b *Batch) error {
	if b.History == nil || strings.HasPrefix(l.identity, "path:") {
		return nil
	}
	current := l.messages
	n := len(current)
	if err := l.charge(48 * n); err != nil {
		return err
	}
	present := make(map[key]bool, n)
	last := make(map[string]int64)
	for _, m := range current {
		st, has := l.steps[m.id]
		present[m.key] = !m.rollback && !m.stepConflict(st, has)
		last[m.session] = m.created
	}
	scanned := make(map[key]bool)
	for _, m := range current {
		if m.user || m.excluded || m.agent == "" {
			continue
		}
		// The parent may no longer have any current messages. A surviving
		// child still needs the state just before it was created.
		for actor := (key{m.session, m.agent}); actor.id != "" && !scanned[actor]; actor.id = l.actors[actor].parent {
			if err := l.charge(64); err != nil {
				return err
			}
			scanned[actor] = true
			err := b.History.MiMoDirectories(l.ctx, directoryScope(l.identity, actor), func(d model.MiMoDirectoryObservation) error {
				k := key{actor.session, d.RecordID}
				_, imported := l.imported[k]
				if present[k] || imported || d.CreatedMS > last[k.session] || b.imports[mirror{k, d.Signature}] {
					return nil
				}
				if d.ZeroBase != nil {
					if err := l.sessionDirectory(k.session, b.History); err != nil {
						return err
					}
					if *d.ZeroBase != l.sessions[k.session].directory {
						return nil
					}
				}
				cwd, ok := projectpath.Normalize(d.CWD)
				if !ok {
					return nil
				}
				if err := l.charge(384 + len(k.id) + len(k.session) + len(actor.id) + len(cwd)); err != nil {
					return err
				}
				l.messages = append(l.messages, message{key: k, created: d.CreatedMS, agent: actor.id, cwd: cwd, directoryOnly: true})
				return nil
			})
			if err != nil {
				return err
			}
		}
	}
	if len(l.messages) != n {
		slices.SortFunc(l.messages, messageOrder)
	}
	return nil
}
