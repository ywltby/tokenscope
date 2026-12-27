package opencode

import (
	"fmt"
	"strings"

	"github.com/ncruces/go-sqlite3"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
)

type columns map[string]bool

func (c columns) has(names ...string) bool {
	for _, name := range names {
		if !c[name] {
			return false
		}
	}
	return true
}

// Only fixed identifiers from project() enter these statements. Never
// evaluate a view, virtual table or generated column in a source database.
func table(s *sqliteengine.Snapshot, name string) (columns, error) {
	var kind string
	if err := s.ForEachRow("PRAGMA main.table_list('"+name+"')", nil, func(row *sqlite3.Stmt) error { kind = row.ColumnText(2); return nil }); err != nil {
		return nil, err
	}
	if kind == "" {
		return nil, nil
	}
	if kind != "table" {
		return nil, ErrSchema
	}
	c := columns{}
	err := s.ForEachRow("PRAGMA main.table_xinfo('"+name+"')", nil, func(row *sqlite3.Stmt) error {
		field := strings.ToLower(row.ColumnText(1))
		if row.ColumnInt64(6) != 0 || ((field == "id") != (row.ColumnInt64(5) > 0)) {
			return ErrSchema
		}
		c[field] = true
		return nil
	})
	if err != nil {
		return nil, err
	}
	if !c["id"] {
		return nil, ErrSchema
	}
	return c, nil
}

func (r *reader) project(s *sqliteengine.Snapshot) error {
	tables := map[string]columns{}
	for _, name := range []string{"message", "session", "session_message", "session_v2", "project", "event"} {
		c, err := table(s, name)
		if err != nil {
			return err
		}
		tables[name] = c
	}
	v1, v2 := tables["message"], tables["session_message"]
	// MiMo uses a related message layout with its own agent ledger.
	if v1["agent_id"] || v1 == nil && v2 == nil {
		return ErrSchema
	}
	if v1 != nil {
		if err := r.messagesFrom(s, "message", v1, "session", tables["session"], tables["project"]); err != nil {
			return err
		}
	}
	if v2 == nil {
		return nil
	}
	sess := "session_v2"
	if tables[sess] == nil {
		sess = "session"
	}
	if err := r.messagesFrom(s, "session_message", v2, sess, tables[sess], tables["project"]); err != nil {
		return err
	}
	if sess == "session_v2" {
		// Missing fields must invalidate an older counter for the same session.
		fields := "NULL,NULL,NULL,NULL,NULL,1"
		haveTotals := tables[sess].has("tokens_input", "tokens_output", "tokens_reasoning", "tokens_cache_write", "tokens_cache_read")
		if haveTotals && tables[sess]["fork_session_id"] {
			fields = "tokens_input,tokens_output,tokens_reasoning,tokens_cache_write,tokens_cache_read,fork_session_id IS NOT NULL"
		}
		err := s.ForEachRow("SELECT id,"+fields+" FROM main.session_v2 ORDER BY id", nil, func(row *sqlite3.Stmt) error {
			sid := textAt(row, 0)
			if !validID(sid) {
				r.Stats.BadLines++
				return nil
			}
			if err := r.reserve(record{identity: identity{session: sid}}); err != nil {
				return err
			}
			if !haveTotals {
				// Older layouts do not promise any session total. Keep them quiet
				// unless a partial counter schema indicates an incomplete copy.
				cols := tables[sess]
				if cols["tokens_input"] || cols["tokens_output"] || cols["tokens_reasoning"] || cols["tokens_cache_write"] || cols["tokens_cache_read"] {
					r.Unattributed = true
				}
				r.Counters = append(r.Counters, model.OpenCodeCounter{SessionID: sid, Blocked: true})
				return nil
			}
			c := model.OpenCodeCounter{SessionID: sid, Blocked: intAt(row, 6) != 0}
			if c.Blocked {
				r.Unattributed = true
			}
			var v [5]uint64
			for i := range v {
				n := intAt(row, i+1)
				if n < 0 {
					r.Unattributed = true
					c.Blocked = true
					break
				}
				v[i] = uint64(n)
			}
			// Each component is a nonnegative signed SQLite integer.
			c.Tokens = model.TokenCounts{Input: v[0], Output: v[1] + v[2], CacheWrite: v[3], CacheRead: v[4]}
			r.Counters = append(r.Counters, c)
			return nil
		})
		if err != nil {
			return err
		}
	}
	if e := tables["event"]; e != nil {
		if !e.has("aggregate_id", "seq", "created", "type", "data") {
			return ErrSchema
		}
		return r.eventsFrom(s, sess)
	}
	return nil
}

func textAt(row *sqlite3.Stmt, i int) string {
	if row.ColumnType(i) == sqlite3.TEXT {
		return row.ColumnText(i)
	}
	return ""
}

func intAt(row *sqlite3.Stmt, i int) int64 {
	if row.ColumnType(i) == sqlite3.INTEGER {
		return row.ColumnInt64(i)
	}
	return -1
}

const modelColumns = `CASE
 WHEN json_type(d,'$.model.id')='text' THEN json_extract(d,'$.model.id')
 WHEN json_type(d,'$.modelID')='text' THEN json_extract(d,'$.modelID')
 WHEN json_type(d,'$.model')='text' THEN json_extract(d,'$.model') END,
 coalesce(json_extract(d,'$.model.variant'),json_extract(d,'$.variant'))`

func (r *reader) messagesFrom(s *sqliteengine.Snapshot, name string, msg columns, session string, sess, projects columns) error {
	v2 := name == "session_message"
	if !msg.has("session_id", "time_created", "time_updated", "data") || !sess.has("directory", "time_created") {
		return ErrSchema
	}
	kind, filter, join, root, legacy, inherited := "CASE WHEN json_valid(m.data) THEN json_extract(m.data,'$.role') END", "", "", "NULL", "0", "0"
	if sess["project_id"] && projects["worktree"] {
		join = " LEFT JOIN main.project p ON p.id=s.project_id AND p.id!='global'"
		root = "p.worktree"
	}
	if v2 {
		if !msg["type"] {
			return ErrSchema
		}
		kind, filter = "m.type", " WHERE m.type IN ('assistant','compaction')"
		if sess["fork_session_id"] {
			inherited = "s.fork_session_id IS NOT NULL AND m.time_created<s.time_created"
			if msg["seq"] && sess["fork_boundary"] {
				boundary := "CASE WHEN json_valid(s.fork_boundary) THEN s.fork_boundary END"
				join += " LEFT JOIN main.session_message b ON b.session_id=s.fork_session_id AND b.id=json_extract(" + boundary + ",'$.messageID')"
				inherited = "CASE WHEN b.seq IS NOT NULL THEN m.seq < b.seq OR (m.seq=b.seq AND json_extract(" + boundary + ",'$.type')='after') ELSE " + inherited + " END"
			}
		}
	} else if sess["version"] {
		legacy = "s.version GLOB '1.[0-9].*' OR s.version GLOB '1.1[0-6].*'"
	}
	// Invalid JSON must still supersede a stale copy with the same identity.
	query := fmt.Sprintf(`WITH rows AS (
 SELECT m.session_id sid,m.id mid,m.time_created created,m.time_updated updated,s.directory dir,%s root,
 %s legacy,%s inherited,json_valid(m.data) valid,CASE WHEN json_valid(m.data) THEN m.data ELSE '{}' END d,%s kind
 FROM main.%s m JOIN main.%s s ON s.id=m.session_id %s %s)
 SELECT sid,mid,created,updated,dir,root,legacy,inherited,valid,kind,
 json_extract(d,'$.time.created'),json_extract(d,'$.time.completed'),json_extract(d,'$.status'),
 %s,json_extract(d,'$.path.cwd'),d -> '$.tokens' FROM rows`, root, legacy, inherited, kind, name, session, join, filter, modelColumns)
	return s.ForEachRow(query, nil, func(row *sqlite3.Stmt) error {
		r.Stats.LinesSeen++
		kind := textAt(row, 9)
		if kind != "assistant" && (!v2 || kind != "compaction") && row.ColumnInt64(8) == 1 {
			return nil
		}
		m := record{
			identity: identity{textAt(row, 0), textAt(row, 1)}, created: intAt(row, 2), updated: intAt(row, 3),
			dir: textAt(row, 4), root: textAt(row, 5), legacy: row.ColumnInt64(6) == 1,
			inherited: row.ColumnInt64(7) == 1, invalid: row.ColumnInt64(8) != 1,
			kind: "m:", terminal: intAt(row, 11) > 0, name: textAt(row, 13), variant: textAt(row, 14), raw: textAt(row, 16),
		}
		if !v2 {
			m.cwd = textAt(row, 15)
			if row.ColumnType(10) != sqlite3.NULL {
				m.created = intAt(row, 10)
			}
		}
		if kind == "compaction" {
			status := textAt(row, 12)
			m.kind, m.terminal, m.failed = "c:", status == "completed" || status == "failed", status == "failed"
		}
		if err := r.reserve(m); err != nil {
			return err
		}
		if prev, ok := r.messages[m.identity]; ok {
			r.Stats.DuplicatesDropped++
			if prev.updated > m.updated || prev.updated == m.updated && !v2 {
				return nil
			}
		}
		r.messages[m.identity] = m
		return nil
	})
}
