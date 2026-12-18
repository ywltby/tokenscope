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

type observation struct {
	at    int64
	state scope
}

func (l *ledger) initial(k key, at int64, history map[string][]observation) scope {
	a := l.actors[k]
	if k.id != "main" && a.parent != "" && a.parent != k.id && a.started > 0 && a.started <= at {
		parent := history[a.parent]
		// Ignore cyclic or disconnected parent chains.
		id := a.parent
		for n := 0; n < 64 && id != ""; n++ {
			if id == k.id {
				break
			}
			if id == "main" {
				i, _ := slices.BinarySearchFunc(parent, a.started, func(o observation, t int64) int { return cmp.Compare(o.at, t) })
				if i > 0 {
					v := parent[i-1].state
					// Keep the parent's project root, but this child's initial
					// directory is the cwd at creation, not the parent's first cwd.
					v.initial, _ = v.paths.CWD()
					v.inherited = true
					return v
				}
				break
			}
			id = l.actors[key{k.session, id}].parent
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
	states[actor] = append(prior, observation{m.created, v})
	return v, evidence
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
		present[m.key] = true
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
