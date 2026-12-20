package mimo

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"

	"github.com/ywltby/tokenscope/internal/core/model"
)

// An explicit import authorizes exclusion in this file. Only a matching
// signature can extend that evidence to another database. Do not publish
// any evidence from a file whose capture could not be completed.
func (b *Batch) includeImports(l *ledger) error {
	if err := b.readHistory(l); err != nil {
		return err
	}
	if len(l.imported) == 0 {
		return nil
	}
	for _, m := range l.messages {
		if _, ok := l.imported[m.key]; ok && !m.user && m.issue == validUsage {
			l.imported[m.key] = m.signature()
		}
	}
	var previous []mirror
	if b.History != nil && !strings.HasPrefix(l.identity, "path:") {
		for k, current := range l.imported {
			ref := model.UsageEvent{Agent: model.MiMo, MiMoSource: l.identity, SessionID: k.session, RecordID: k.id}
			_, request, _ := ref.NativeIdentity()
			sig, err := b.History.MiMoObservationSignature(l.ctx, request, ref.NativeSourceKey())
			if err != nil {
				return err
			}
			past, err := b.History.MiMoPastSignatures(l.ctx, request, ref.NativeSourceKey())
			if err != nil {
				return err
			}
			if err := l.charge(len(past) * 160); err != nil {
				return err
			}
			for _, v := range past {
				previous = append(previous, mirror{k, v})
			}
			if current == "" {
				l.imported[k] = sig
			} else if sig != "" && sig != current {
				previous = append(previous, mirror{k, sig})
			}
		}
	}
	if b.imports == nil {
		b.imports = make(map[mirror]bool)
	}
	for _, m := range previous {
		b.imports[m] = true
	}
	for k, sig := range l.imported {
		if sig != "" {
			b.imports[mirror{k, sig}] = true
		}
	}
	return l.ctx.Err()
}

// Exclude confirmed imports before any actor observes their cwd. Check
// history in bounded pages so old mirrors cannot reintroduce a workspace
// after the original import ledger disappears.
func (b *Batch) readHistory(l *ledger) error {
	for page := range slices.Chunk(l.messages, 256) {
		if err := l.ctx.Err(); err != nil {
			return err
		}
		keys := make([]string, 0, len(page))
		sources := make([]string, 0, len(page))
		for i, m := range page {
			_, local := l.imported[m.key]
			if local {
				page[i].excluded = true
			} else if b.History != nil && !m.user {
				keys = append(keys, model.IdentityPair(m.session, m.id))
				sources = append(sources, m.sourceKey(l.identity))
			}
		}
		if len(keys) == 0 {
			continue
		}
		proofs, err := b.History.MiMoImportProofs(l.ctx, keys)
		if err != nil {
			return err
		}
		prior, err := b.History.MiMoPriorEvidence(l.ctx, keys, sources)
		if err != nil {
			return err
		}
		for i, m := range page {
			rows := proofs[model.IdentityPair(m.session, m.id)]
			if m.excluded || m.user {
				continue
			}
			source := m.sourceKey(l.identity)
			p := prior[source]
			page[i].rollback = !strings.HasPrefix(l.identity, "path:") && p.UpdatedMS > m.updated
			if _, has := l.steps[m.id]; !has && (p.PendingStep || p.VerifiedUsage != "") {
				page[i].needsStep = p.RequiresStep(m.usage.signature())
			}
			if len(rows) == 0 {
				continue
			}
			signature := ""
			if m.issue == validUsage {
				signature = m.signature()
			}
			for _, p := range rows {
				if p.Matches(source, signature) {
					page[i].excluded = true
					// A disappeared import ledger does not make the original
					// source native again. Propagate its corrected signature
					// before projecting any other database in this batch.
					if p.SourceKey == source && !strings.HasPrefix(l.identity, "path:") && signature != "" && p.Signature != signature {
						if err := l.charge(192 + len(m.session) + len(m.id)); err != nil {
							return err
						}
						l.imported[m.key] = signature
					}
				}
			}
		}
	}
	return nil
}

func (m message) sourceKey(identity string) string {
	return (model.UsageEvent{Agent: model.MiMo, MiMoSource: identity, SessionID: m.session, RecordID: m.id}).NativeSourceKey()
}

// A projection signature is evidence for copies of a known identity. It
// never merges different request IDs. Keep the raw output/reasoning split.
func (m message) signature() string {
	h := sha256.New()
	fmt.Fprintf(h, "%d/%q/%v", m.created, m.model, m.usage)
	return hex.EncodeToString(h.Sum(nil))
}

// An end step corroborates only the five token fields. Metadata may be
// repaired independently, even when that step is no longer available.
func (u usage) signature() string {
	sum := sha256.Sum256([]byte(fmt.Sprint(u)))
	return hex.EncodeToString(sum[:])
}

func (l *ledger) reserveEvent() error {
	n := len(l.Events) + len(l.Deferred) + len(l.Imported) + 1
	if n > l.limit {
		return &BudgetError{int64(n), int64(l.limit), "events"}
	}
	return nil
}

func (l *ledger) deferMessage(k key, reason string) error {
	if err := l.reserveEvent(); err != nil {
		return err
	}
	if err := l.charge(512 + len(k.session) + len(k.id)); err != nil {
		return err
	}
	l.Deferred = append(l.Deferred, model.UsageEvent{Agent: model.MiMo, SourcePath: l.path, MiMoSource: l.identity, SessionID: k.session, RecordID: k.id, MiMoPending: true, MiMoPendingReason: reason, Model: model.UnknownModel})
	return nil
}

// Compare prefixes in message order using only role, timestamp, model,
// usage and the in-session ordinal of the remapped parent. Recording the
// earliest start for each digest keeps this linear even with many forks.
// Ambiguous same-start sessions and one matching call remain independent.
func (l *ledger) forkPrefixes() (map[key]bool, error) {
	type digest [sha256.Size]byte
	type prefix struct {
		session    string
		start, end int
		hash       digest
	}
	first := make(map[digest]int64)
	var candidates []prefix
	for start := 0; start < len(l.messages); {
		sid := l.messages[start].session
		created := l.sessions[sid].created
		parents := map[string]int{}
		h := sha256.New()
		valid := created > 0
		calls := 0
		i := start
		for ; i < len(l.messages) && l.messages[i].session == sid; i++ {
			if err := l.ctx.Err(); err != nil {
				return nil, err
			}
			if !valid {
				continue
			}
			m := l.messages[i]
			if m.user {
				parents[m.id] = i - start + 1
				fmt.Fprintf(h, "u%d/", m.created)
				continue
			}
			ordinal := parents[m.parent]
			if ordinal == 0 || m.issue != validUsage {
				valid = false
				continue
			}
			fmt.Fprintf(h, "a%d/%d/%q/%v/", m.created, ordinal, m.model, m.usage)
			if m.usage != (usage{}) {
				calls++
			}
			if calls < 2 {
				continue
			}
			if err := l.charge(160); err != nil {
				return nil, err
			}
			var hash digest
			h.Sum(hash[:0])
			if old := first[hash]; old == 0 || created < old {
				first[hash] = created
			}
			candidates = append(candidates, prefix{sid, start, i, hash})
		}
		start = i
	}
	forks := map[key]bool{}
	// The longest hit contains the earlier candidates, so mark it once.
	last := ""
	for i := len(candidates) - 1; i >= 0; i-- {
		p := candidates[i]
		if p.session == last || first[p.hash] >= l.sessions[p.session].created {
			continue
		}
		last = p.session
		for _, m := range l.messages[p.start : p.end+1] {
			if !m.user {
				forks[m.key] = true
			}
		}
	}
	return forks, nil
}
