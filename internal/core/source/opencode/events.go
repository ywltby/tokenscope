package opencode

import (
	"github.com/ncruces/go-sqlite3"
	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
)

// A terminal step and its projected assistant message represent the same
// call. Keep the last positive step under the message identity and use the
// independent event IDs for earlier attempts, even when their usage matches.
func (r *reader) eventsFrom(s *sqliteengine.Snapshot, session string) error {
	starts := map[identity]record{}
	attempts := map[identity]record{}
	query := `WITH rows AS (
 SELECT e.aggregate_id sid,e.id eid,e.created,e.seq,e.type,s.directory,
 CASE WHEN json_valid(e.data) THEN e.data ELSE '{}' END d
 FROM main.event e JOIN main.` + session + ` s ON s.id=e.aggregate_id
 WHERE e.type IN ('session.step.started.1','session.step.ended.1','session.step.failed.1','session.usage.recorded.1'))
 SELECT sid,eid,created,type,directory,json_extract(d,'$.sessionID'),json_extract(d,'$.source'),
 json_extract(d,'$.assistantMessageID'),json_extract(d,'$.started'),` + modelColumns + `,d -> '$.tokens'
 FROM rows ORDER BY sid,seq,eid`
	err := s.ForEachRow(query, nil, func(row *sqlite3.Stmt) error {
		r.Stats.LinesSeen++
		m := record{
			identity: identity{textAt(row, 0), textAt(row, 1)}, created: intAt(row, 2), updated: intAt(row, 2),
			dir: textAt(row, 4), name: textAt(row, 9), variant: textAt(row, 10), raw: textAt(row, 11), terminal: true,
		}
		if !validID(m.session) || !validID(m.id) || m.session != textAt(row, 5) || m.created <= 0 {
			r.Stats.BadLines++
			return nil
		}
		if err := r.reserve(m); err != nil {
			return err
		}
		switch textAt(row, 3) {
		case "session.usage.recorded.1":
			switch textAt(row, 6) {
			case "compaction":
				m.kind = "z:"
			case "title", "generate":
				m.kind = "u:"
			default:
				return nil
			}
			return r.emit(m)
		}
		k := identity{m.session, textAt(row, 7)}
		if !validID(k.id) {
			r.Stats.BadLines++
			return nil
		}
		if textAt(row, 3) == "session.step.started.1" {
			if ts := intAt(row, 8); ts > 0 {
				m.created = ts
			}
			starts[k] = m
			return nil
		}
		a, hasStart := starts[k]
		delete(starts, k)
		if _, ok := r.tokens(m); !ok {
			return nil
		}
		msg, exists := r.messages[k]
		if exists && msg.inherited {
			return nil
		}
		if hasStart {
			m.name, m.variant, m.created = a.name, a.variant, a.created
		}
		m.kind = "s:"
		if prev, ok := attempts[k]; ok {
			if err := r.emit(prev); err != nil {
				return err
			}
		}
		attempts[k] = m
		return nil
	})
	if err != nil {
		return err
	}
	for k, m := range attempts {
		if msg, ok := r.messages[k]; ok {
			if msg.terminal && !msg.invalid && msg.updated > m.updated && msg.raw != "" {
				// A later valid terminal projection may correct the final attempt.
				if _, ok := r.tokens(msg); ok {
					continue
				}
			}
			if m.name == "" {
				m.name, m.variant = msg.name, msg.variant
			}
			if m.created == m.updated && msg.created > 0 {
				m.created = msg.created
			}
			m.root = msg.root
			m.updated = max(m.updated, msg.updated)
		}
		m.identity, m.kind = k, "m:"
		r.messages[k] = m
	}
	return nil
}
