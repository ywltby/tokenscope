package e2e

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/settings"
	"github.com/ywltby/tokenscope/internal/core/sqliteengine"
)

func businessScenarios() map[string]scenarioFunc {
	return map[string]scenarioFunc{
		"ui-identity": businessIdentity, "ui-pricing": businessPricing,
		"ui-cache-tiers": businessCacheTiers, "ui-ccs-import": businessCCS,
	}
}

func businessCheck(c *Case, id string, ok bool, observation string) error {
	c.check(id, ok, observation)
	if !ok {
		return fmt.Errorf("%s: %s", id, observation)
	}
	return nil
}

type businessTraceEntry struct {
	Event  string `json:"event"`
	Origin string `json:"origin"`
	Path   string `json:"path"`
	Seq    uint64 `json:"seq"`
	Agent  string `json:"agent"`
}

func businessTrace(c *Case) ([]businessTraceEntry, error) {
	root := c.Root
	body, err := readFixtureFile(c.Ctx, filepath.Join(root, "acceptance-trace.jsonl"))
	if err != nil {
		return nil, err
	}
	// A live writer may not have committed the final newline yet.
	end := bytes.LastIndexByte(body, '\n') + 1
	sc := bufio.NewScanner(bytes.NewReader(body[:end]))
	sc.Buffer(make([]byte, 4096), 1<<20)
	var out []businessTraceEntry
	for sc.Scan() {
		var r businessTraceEntry
		if err := json.Unmarshal(sc.Bytes(), &r); err != nil {
			return nil, err
		}
		if r.Seq != uint64(len(out)+1) || r.Event == "" {
			return nil, fmt.Errorf("invalid business trace sequence at position %d: %+v", len(out)+1, r)
		}
		if r.Path != "" {
			rel, err := filepath.Rel(root, r.Path)
			if err != nil || !filepath.IsLocal(rel) {
				return nil, fmt.Errorf("business trace escaped case root: %s", r.Path)
			}
		}
		out = append(out, r)
	}
	return out, sc.Err()
}

func businessTraceCount(rows []businessTraceEntry, event string) int {
	n := 0
	for _, row := range rows {
		if row.Event == event {
			n++
		}
	}
	return n
}

func businessHistory(c *Case) string { return filepath.Join(c.Data, "history.db") }

func businessFailureEvidence(c *Case, err *error) {
	if *err == nil || len(c.sessions) == 0 {
		return
	}
	s := c.sessions[len(c.sessions)-1]
	nodes, treeErr := s.Tree()
	if len(nodes) > 1800 {
		nodes = nodes[:1800]
	}
	if treeErr == nil {
		c.Record("failure_native_tree", nodes)
	} else {
		c.Record("failure_native_tree_error", treeErr.Error())
	}
	if captureErr := s.Capture("failure"); captureErr != nil {
		c.Record("failure_capture_error", captureErr.Error())
	}
}

func businessMoveFixture(ctx context.Context, src, dst string) error {
	return retrySharing(ctx, func() error {
		if _, err := os.Lstat(dst); err == nil {
			return fmt.Errorf("fixture holding path is not vacant: %s", dst)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("check fixture holding path %s: %w", dst, err)
		}
		return os.Rename(src, dst)
	})
}

func businessInWindow(n Node, w Window) bool {
	if !uiVisible(n) {
		return false
	}
	x, y := n.Bounds.Center()
	return x > 0 && x < w.ContentBounds.Width && y > 53 && y < w.ContentBounds.Height
}

type businessTableRow struct {
	Node Node
	Text []string
}

func businessUnder(n Node, parent string, byID map[string]Node) bool {
	for i, p := 0, n.Parent; p != "" && i < 80; i, p = i+1, byID[p].Parent {
		if p == parent {
			return true
		}
	}
	return false
}

func businessNodesByID(nodes []Node) map[string]Node {
	out := make(map[string]Node, len(nodes))
	for _, n := range nodes {
		out[n.ID] = n
	}
	return out
}

func businessTable(nodes []Node, label string) (Node, []businessTableRow) {
	index := businessNodesByID(nodes)
	for _, table := range nodes {
		if table.Role != "table" || table.Label != label {
			continue
		}
		var found []businessTableRow
		for _, row := range nodes {
			if row.Role != "row" || !businessUnder(row, table.ID, index) {
				continue
			}
			data := businessTableRow{Node: row}
			for _, n := range nodes {
				if n.Label != "" && n.Role != "columnHeader" && n.Role != "row" && businessUnder(n, row.ID, index) {
					data.Text = append(data.Text, n.Label)
				}
			}
			found = append(found, data)
		}
		return table, found
	}
	return Node{}, nil
}

type businessScrollPos struct {
	outerChildID string
	outerChildY  int
	tableY       int
	firstRowID   string
	firstRowY    int
	lastRowID    string
	lastRowY     int
	rowCount     int
}

func businessTableViewport(nodes []Node, table string, w Window) (Node, bool) {
	if table == "" {
		return Node{}, false
	}
	var tableID string
	for _, n := range nodes {
		if n.Role == "table" && n.Label == table {
			tableID = n.ID
			break
		}
	}
	if tableID == "" {
		return Node{}, false
	}
	for _, list := range nodes {
		if list.Parent == tableID && list.Role == "group" && list.Bounds.Height >= 100 &&
			list.Bounds.Y >= 53 && list.Bounds.Y+list.Bounds.Height <= w.ContentBounds.Height+4 {
			return list, true
		}
	}
	return Node{}, false
}

func businessScrollSnapshot(nodes []Node, table string, w Window) businessScrollPos {
	var pos businessScrollPos
	var scrollID string
	for _, n := range nodes {
		if n.Role == "scroll" && n.Label != "" && n.Bounds.Width > w.ContentBounds.Width/2 &&
			n.Bounds.Height > w.ContentBounds.Height/2 {
			scrollID = n.ID
			break
		}
	}
	if scrollID != "" {
		for _, n := range nodes {
			if n.Parent == scrollID {
				pos.outerChildID = n.ID
				pos.outerChildY = int(math.Round(n.Bounds.Y))
				break
			}
		}
	}
	if table == "" {
		return pos
	}
	var tableID, listID string
	for _, n := range nodes {
		if n.Role == "table" && n.Label == table {
			tableID = n.ID
			pos.tableY = int(math.Round(n.Bounds.Y))
			break
		}
	}
	if tableID == "" {
		return pos
	}
	for _, n := range nodes {
		if n.Parent == tableID && n.Role == "group" {
			listID = n.ID
			break
		}
	}
	if listID != "" {
		for _, n := range nodes {
			if n.Parent != listID {
				continue
			}
			y := int(math.Round(n.Bounds.Y))
			if pos.rowCount == 0 {
				pos.firstRowID, pos.firstRowY = n.ID, y
			}
			pos.lastRowID, pos.lastRowY = n.ID, y
			pos.rowCount++
		}
		return pos
	}
	_, rows := businessTable(nodes, table)
	pos.rowCount = len(rows)
	if len(rows) > 0 {
		pos.firstRowID, pos.firstRowY = rows[0].Node.ID, int(math.Round(rows[0].Node.Bounds.Y))
		last := rows[len(rows)-1].Node
		pos.lastRowID, pos.lastRowY = last.ID, int(math.Round(last.Bounds.Y))
	}
	return pos
}

func businessWaitScrollStep(
	s *Session, w Window, table string, before businessScrollPos,
	match func([]Node, Window) (Node, bool), ceiling time.Duration,
) ([]Node, Node, bool, error) {
	deadline := time.Now().Add(ceiling)
	var latest []Node
	for {
		remaining := time.Until(deadline)
		delay := min(20*time.Millisecond, remaining)
		if delay > 0 {
			select {
			case <-s.Case.Ctx.Done():
				return nil, Node{}, false, s.Case.Ctx.Err()
			case <-time.After(delay):
			}
		}
		nodes, err := s.Tree()
		if err != nil {
			return nil, Node{}, false, err
		}
		latest = nodes
		if hit, matched := match(nodes, w); matched && businessInWindow(hit, w) {
			return nodes, hit, true, nil
		}
		if businessScrollSnapshot(nodes, table, w) != before || !time.Now().Before(deadline) {
			return latest, Node{}, false, nil
		}
	}
}

// businessSeek scans the actual scroll surfaces. The page is scrolled in the
// outer gutter. When a target table fills its own viewport, scan its native
// virtual rows directly with settled precise steps so a delayed paint never
// stacks wheel glides across a virtual window.
func businessSeek(s *Session, want, table string, match func([]Node, Window) (Node, bool)) (Node, error) {
	w, err := uiWindow(s)
	if err != nil {
		return Node{}, err
	}
	y := w.ContentBounds.Height - 45
	gutter := 14.0
	revealed := make(map[string]bool)
	rewoundTable := false
	nodes, err := s.Tree()
	if err != nil {
		return Node{}, err
	}
	for step := range 140 {
		hit, matched := match(nodes, w)
		if matched {
			if businessInWindow(hit, w) {
				return hit, nil
			}
			if hit.Supports("scrollIntoView") && !revealed[hit.ID] {
				before := businessScrollSnapshot(nodes, table, w)
				if err := s.Client.Act(s.Case.Ctx, s.Window, hit.ID, "scrollIntoView", nil); err != nil {
					var perr *ProtocolError
					if errors.As(err, &perr) && perr.Code == "no_element" {
						// A virtual row can unmount between Tree and Act when an
						// asynchronous frame updates the list; re-read and continue.
						nodes, err = s.Tree()
						if err != nil {
							return Node{}, err
						}
						continue
					}
					return Node{}, err
				}
				revealed[hit.ID] = true
				next, found, ok, err := businessWaitScrollStep(s, w, table, before, match, 400*time.Millisecond)
				if err != nil {
					return Node{}, err
				}
				if ok {
					return found, nil
				}
				nodes = next
				continue
			}
		}
		for _, n := range nodes {
			if n.Role == "scroll" && n.Label != "" && n.Bounds.Width > w.ContentBounds.Width/2 &&
				n.Bounds.Height > w.ContentBounds.Height/2 {
				gutter = n.Bounds.X + 12
				break
			}
		}
		list, hasList := businessTableViewport(nodes, table, w)
		x, at, distance, waitCeiling := gutter, y, 255.0, 400*time.Millisecond
		switch {
		case matched:
			if hasList && businessUnder(hit, list.ID, businessNodesByID(nodes)) {
				x, at = list.Bounds.Center()
				switch {
				case hit.Bounds.Y < list.Bounds.Y:
					distance = -max(120, list.Bounds.Y-hit.Bounds.Y+40)
				case hit.Bounds.Y+hit.Bounds.Height > list.Bounds.Y+list.Bounds.Height:
					distance = max(120, hit.Bounds.Y+hit.Bounds.Height-(list.Bounds.Y+list.Bounds.Height)+40)
				default:
					distance = 120
				}
			} else if hit.Bounds.Y < 53 {
				distance = -max(160, 72-hit.Bounds.Y)
			}
		case step == 0:
			distance, waitCeiling = -3500, 200*time.Millisecond
		case hasList:
			x, at = list.Bounds.Center()
			if !rewoundTable {
				// A previously opened row can leave the virtual
				// list below an earlier target not yet in the tree.
				distance, rewoundTable, waitCeiling = -20000, true, 200*time.Millisecond
			} else {
				distance = 220
			}
		}
		before := businessScrollSnapshot(nodes, table, w)
		if err = s.scrollPrecise(x, at, 0, distance); err != nil {
			return Node{}, err
		}
		next, found, ok, err := businessWaitScrollStep(s, w, table, before, match, waitCeiling)
		if err != nil {
			return Node{}, err
		}
		if ok {
			return found, nil
		}
		nodes = next
	}
	return Node{}, fmt.Errorf("native scroll could not reveal %s in %q", want, table)
}

func businessReveal(s *Session, label string, match func(Node) bool) (Node, error) {
	return businessSeek(s, label, "", func(nodes []Node, window Window) (Node, bool) {
		var fallback Node
		for _, n := range nodes {
			if n.Label == label && (match == nil || match(n)) {
				if businessInWindow(n, window) {
					return n, true
				}
				fallback = n
			}
		}
		return fallback, fallback.ID != ""
	})
}

func businessClick(s *Session, n Node) error {
	return s.Click(n.Bounds.Center())
}

func businessPress(s *Session, label string) error {
	n, err := businessReveal(s, label, func(n Node) bool {
		return n.Supports("press") || n.Role == "button" || n.Role == "radio"
	})
	if err != nil {
		return err
	}
	if n.Supports("press") {
		return s.Client.Act(s.Case.Ctx, s.Window, n.ID, "press", nil)
	}
	return businessClick(s, n)
}

func businessGoSummary(s *Session) error {
	if err := s.Press("Summary"); err != nil {
		return err
	}
	return businessWaitRoute(s, "Usage summary")
}

func businessGoSettings(s *Session, section string) error {
	if err := uiSettingsSection(s, section); err != nil {
		return err
	}
	return businessWaitRoute(s, section)
}

func businessWaitRoute(s *Session, label string) error {
	// KeepAlive can restore a scrolled page whose heading is offscreen.
	return uiEventually(s.Case.Ctx, 6*time.Second, "mounted page "+label, func() (bool, error) {
		nodes, err := s.Tree()
		return slices.ContainsFunc(nodes, func(n Node) bool {
			return n.Role == "scroll" && n.Label == label
		}), err
	})
}

func businessSelect(s *Session, label, option string, persisted bool) error {
	control, err := businessReveal(s, label, func(n Node) bool {
		return n.Role == "comboBox" || n.Role == "popUpButton"
	})
	if err != nil {
		return err
	}
	if control.Value == option {
		return nil
	}
	var before []businessTraceEntry
	if persisted {
		before, err = businessTrace(s.Case)
		if err != nil {
			return err
		}
	}
	if err := businessClick(s, control); err != nil {
		return err
	}
	if err := s.Press(option); err != nil {
		return err
	}
	return uiEventually(s.Case.Ctx, 5*time.Second, "native select "+label+" reached "+option, func() (bool, error) {
		nodes, err := s.Tree()
		selected := slices.ContainsFunc(nodes, func(n Node) bool {
			return n.ID == control.ID && n.Value == option
		})
		if err != nil || !selected || !persisted {
			return selected, err
		}
		return settingsUpdatedSince(s.Case, len(before))
	})
}

func businessActivateRow(s *Session, row Node) error {
	live, err := businessSeek(s, row.Label, "Aggregation", func(nodes []Node, _ Window) (Node, bool) {
		for _, n := range nodes {
			if n.ID == row.ID && n.Role == "row" {
				return n, true
			}
		}
		return Node{}, false
	})
	if err != nil {
		return err
	}
	return s.Client.Act(s.Case.Ctx, s.Window, live.ID, "press", nil)
}

func businessFindRow(s *Session, table, hint string, matches func(businessTableRow) bool) (businessTableRow, error) {
	var out businessTableRow
	_, err := businessSeek(s, hint, table, func(nodes []Node, window Window) (Node, bool) {
		out = businessTableRow{}
		_, rows := businessTable(nodes, table)
		for _, r := range rows {
			if matches(r) {
				out = r
				if businessInWindow(r.Node, window) {
					return r.Node, true
				}
			}
		}
		return out.Node, out.Node.ID != ""
	})
	return out, err
}

func businessGroup(s *Session, label string, requests int) (businessTableRow, error) {
	return businessFindRow(s, "Aggregation", label, func(r businessTableRow) bool {
		// The Requests cell precedes the final cost cell.
		return r.Node.Label == label && len(r.Text) >= 7 && r.Text[5] == strconv.Itoa(requests)
	})
}

// The two projects share a display name but have different request counts.
// Exercise both directions before drilling into the reordered table.
func businessSortProjects(s *Session) error {
	if err := uiVisualScroll(s, "Aggregation", "table", 120, 215); err != nil {
		return err
	}
	for _, direction := range []string{"sortDescending", "sortAscending"} {
		header, err := businessReveal(s, "Requests", func(n Node) bool { return n.Role == "columnHeader" })
		if err != nil {
			return err
		}
		if err = businessClick(s, header); err != nil {
			return err
		}
		if err = uiEventually(s.Case.Ctx, 5*time.Second, "project requests "+direction, func() (bool, error) {
			nodes, err := s.Tree()
			if err != nil {
				return false, err
			}
			// The initial name order also places the 16-request project first.
			// Require the new header state and both rows in the same frame.
			current, ok := uiNamedRole(nodes, "Requests", "columnHeader")
			if !ok || !slices.Contains(current.States, direction) {
				return false, nil
			}
			_, rows := businessTable(nodes, "Aggregation")
			positions := make(map[string]float64)
			for _, r := range rows {
				if r.Node.Label == "tokenscope" && uiVisible(r.Node) && len(r.Text) >= 7 {
					positions[r.Text[5]] = r.Node.Bounds.Y
				}
			}
			a, hasA := positions["16"]
			b, hasB := positions["2"]
			if !hasA || !hasB || a == b || (a < b) != (direction == "sortDescending") {
				return false, nil
			}
			s.Case.Record("project_requests_"+direction, positions)
			return true, nil
		}); err != nil {
			return err
		}
	}
	return nil
}

func businessGroupBy(s *Session, dimension, heading string) error {
	if err := businessPress(s, dimension); err != nil {
		return err
	}
	_, err := s.Wait(heading)
	return err
}

func businessAppFilter(s *Session, app string) error {
	n, err := businessReveal(s, app, func(n Node) bool { return n.Role == "radio" })
	if err != nil {
		return err
	}
	if !slices.Contains(n.States, "checked") {
		if err := s.Client.Act(s.Case.Ctx, s.Window, n.ID, "press", nil); err != nil {
			return err
		}
	}
	return uiEventually(s.Case.Ctx, 6*time.Second, "checked app filter "+app, func() (bool, error) {
		nodes, err := s.Tree()
		return slices.ContainsFunc(nodes, func(item Node) bool {
			return item.Label == app && item.Role == "radio" && slices.Contains(item.States, "checked")
		}), err
	})
}

func businessExactLabels(nodes []Node, expected ...string) bool {
	for _, label := range expected {
		if !slices.ContainsFunc(nodes, func(n Node) bool { return n.Label == label }) {
			return false
		}
	}
	return true
}

type identityFact struct {
	App, Model, Record, Project, CWD, Session string
	Tokens                                    [4]string
}

func readIdentityFacts(ctx context.Context, history string) ([]identityFact, error) {
	db, err := sqliteengine.OpenReadOnly(history, time.Second)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	rows, err := db.QueryContext(ctx, `SELECT app, model_raw, coalesce(record_id,''), coalesce(project_key,''),
	coalesce(event_cwd,''), coalesce(session_id,''), input_tokens, output_tokens, cache_write_tokens, cache_read_tokens
	FROM usage_events ORDER BY event_key`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var facts []identityFact
	for rows.Next() {
		var f identityFact
		if err := rows.Scan(&f.App, &f.Model, &f.Record, &f.Project, &f.CWD, &f.Session,
			&f.Tokens[0], &f.Tokens[1], &f.Tokens[2], &f.Tokens[3]); err != nil {
			return nil, err
		}
		facts = append(facts, f)
	}
	return facts, rows.Err()
}

func businessIdentity(c *Case) error {
	if err := businessIdentityHistory(c); err != nil {
		return err
	}
	if err := c.Subcase("free-tier-drill", businessFreeTierDrill); err != nil {
		return err
	}
	return c.Subcase("legacy-model-drill", businessIdentityLegacy)
}

func businessFreeTierDrill(c *Case) (err error) {
	defer businessFailureEvidence(c, &err)
	if err = uiSeed(c, nil); err != nil {
		return err
	}
	const session = "wb111111-2222-4333-8444-555555555555"
	wb := filepath.Join(c.Root, "sources", "workbuddy", "projects", businessProjectSlug, session+".jsonl")
	if err = writeBusinessRows(wb,
		businessWorkBuddy("free", session, "message", businessProjectC, "hy4-flash-free", 1791900000000, 3000, 30, 500),
		businessWorkBuddy("next", session, "message", businessProjectC, "hy4.1-flash-free", 1791900001000, 2000, 20, 400)); err != nil {
		return err
	}
	cb := filepath.Join(c.Root, "sources", "codebuddy-cli", "projects", "p", "paid.jsonl")
	if err = writeBusinessRows(cb, businessJSON{"type": "message", "role": "assistant", "sessionId": "paid",
		"cwd": businessProjectC, "timestamp": 1791900002000, "providerData": businessJSON{
			"messageId": "m1", "stepSeq": 1, "model": "hy4flash",
			"rawUsage": businessJSON{"prompt_tokens": 1000000, "completion_tokens": 10}}}); err != nil {
		return err
	}
	const prices = "[[model]]\nprefix='hy4-flash-free'\ninput=0.0\noutput=0.0\ncache_read=0.0\n" +
		"[[model]]\nprefix='hy4flash'\ninput=2.0\noutput=0.0\n"
	if err = writeBusinessFixtureFile(filepath.Join(c.Data, "pricing.toml"), []byte(prices)); err != nil {
		return err
	}
	s, err := c.Start()
	if err != nil {
		return err
	}
	if err = uiWaitRequests(s, 3, 15*time.Second); err != nil {
		return err
	}
	if err = businessGroupBy(s, "By model", "Usage by model"); err != nil {
		return err
	}
	if _, err = businessGroup(s, "hy4.1-flash-free", 1); err != nil {
		return err
	}
	row, err := businessGroup(s, "Hy4 flash", 2)
	if err != nil {
		return err
	}
	c.Record("free_tier_group", row.Text)
	if err = businessActivateRow(s, row.Node); err != nil {
		return err
	}
	if err = businessWaitDrill(c, "model", "tencent/hy4flash"); err != nil {
		return err
	}
	for _, item := range []struct{ app, id, cost string }{{"WorkBuddy", "hy4-flash-free", "$0.00"}, {"CodeBuddy CLI", "hy4flash", "$2.00"}} {
		if _, err = businessFindRow(s, "Request details", item.id, func(r businessTableRow) bool {
			return slices.Contains(r.Text, item.app) && slices.Contains(r.Text, item.id) && slices.Contains(r.Text, item.cost)
		}); err != nil {
			return err
		}
	}
	if err = s.Capture("hy4-flash-drill"); err != nil {
		return err
	}
	c.check("confirmed_free_tier_drill", true, "Hy4 flash 合并两条请求，下钻保留两个应用的原始 ID 和各自费用，4.1 版本独立。")
	return uiClose(s)
}

const businessAntigravityPricing = `[[model]]
prefix = "synthetic-agy-model-high"
input = 2.0
output = 3.0
cache_read = 1.0

[[model]]
prefix = "provider/unknown"
input = 100.0
output = 100.0
cache_read = 100.0
`

func businessIdentityHistory(c *Case) (err error) {
	defer businessFailureEvidence(c, &err)
	if err := uiSeed(c, nil); err != nil {
		return err
	}
	claudeLog, err := writeIdentityFixture(c.Root, true)
	if err != nil {
		return err
	}
	if err := writeBusinessFixtureFile(filepath.Join(c.Data, "pricing.toml"), []byte(businessAntigravityPricing)); err != nil {
		return err
	}
	online := newBusinessPricingFixture()
	defer online.server.Close()
	env := map[string]string{"TOKENSCOPE_ACCEPTANCE_PRICING_BASE": online.server.URL}
	s, err := c.Start(env)
	if err != nil {
		return err
	}
	if err = uiWaitRequests(s, 23, 15*time.Second); err != nil {
		return err
	}
	baseline, err := readIdentityFacts(c.Ctx, businessHistory(c))
	if err != nil {
		return err
	}
	c.Record("identity_facts", baseline)
	if err = businessGoSettings(s, "Pricing"); err != nil {
		return err
	}
	if err = businessPress(s, "Sync prices"); err != nil {
		return err
	}
	if err = uiEventually(c.Ctx, 12*time.Second, "identity price snapshots", func() (bool, error) {
		_, e := os.Stat(filepath.Join(c.Data, "pricing-modelsdev.json"))
		return e == nil && online.modelsHits.Load() == 1 && online.routerHits.Load() == 1, nil
	}); err != nil {
		return err
	}
	if err = businessGoSummary(s); err != nil {
		return err
	}
	if err = businessGroupBy(s, "By project", "Usage by project"); err != nil {
		return err
	}
	if err = businessSortProjects(s); err != nil {
		return err
	}
	var projects = make(map[string][]identityFact)
	for _, fact := range baseline {
		projects[fact.Project] = append(projects[fact.Project], fact)
	}
	shared, err := businessGroup(s, "tokenscope", 16)
	if err != nil {
		return err
	}
	other, err := businessGroup(s, "tokenscope", 2)
	if err != nil {
		return err
	}
	if err = businessCheck(c, "project_same_path_merges_across_agents", len(projects[businessProjectC]) == 16 &&
		shared.Node.ID != other.Node.ID && len(projects[businessProjectD]) == 2,
		fmt.Sprintf("distinct native rows %s / %s, shared project=%v", shared.Node.ID, other.Node.ID, projects[businessProjectC])); err != nil {
		return err
	}
	if err = businessCheck(c, "project_label_is_last_segment", shared.Node.Label == other.Node.Label,
		"两个不同盘符的项目都显示最后一段 tokenscope，行键仍独立"); err != nil {
		return err
	}
	for _, probe := range []struct{ contract, id, project, event string }{
		{"project_subdir_stays_in_root", "msg-acceptance-2", businessProjectC, businessProjectC + "/src"},
		{"project_out_of_root_switches", "msg-acceptance-4", businessProjectB, businessProjectB + "/123"},
	} {
		ok := slices.ContainsFunc(projects[probe.project], func(f identityFact) bool {
			return f.Record == probe.id && strings.EqualFold(strings.ReplaceAll(f.CWD, `\`, "/"), probe.event)
		})
		if err = businessCheck(c, probe.contract, ok, fmt.Sprint(projects[probe.project])); err != nil {
			return err
		}
	}
	if err = businessExerciseDrill(s, shared, "project", businessProjectC, "Claude_Opus_5.5"); err != nil {
		return err
	}
	if err = businessGroupBy(s, "By model", "Usage by model"); err != nil {
		return err
	}
	opus, err := businessGroup(s, "Claude Opus 5.5", 6)
	if err != nil {
		return err
	}
	if err = businessCheck(c, "model_variants_merge_with_friendly_name", !slices.Contains(opus.Text, "›") &&
		!slices.Contains(opus.Text, "Synthetic Opus 5.5") && !slices.Contains(opus.Text, "claudeopus55") &&
		!slices.Contains(opus.Text, "anthropic/claudeopus55"),
		fmt.Sprint(opus.Text)); err != nil {
		return err
	}
	c.Prove("confirmed_model_stats_grouping", "真实按模型聚合中，跨应用两种原始拼写合并为 Claude Opus 5.5 的 6 条请求，模型行没有箭头或渠道展示名")
	if err = businessExerciseDrill(s, opus, "model", "anthropic/claudeopus55", "Claude_Opus_5.5", "claude-opus-5-5"); err != nil {
		return err
	}
	c.check("model_detail_keeps_raw_names", true, "真实模型下钻保留 Claude_Opus_5.5 和 claude-opus-5-5")
	if err = businessGroupBy(s, "By day", "Usage trend"); err != nil {
		return err
	}
	day, err := businessGroup(s, "2026-10-06", 2)
	if err != nil {
		return err
	}
	if err = businessExerciseDrill(s, day, "day", "2026-10-06", "claude-opus-5-5"); err != nil {
		return err
	}
	c.check("drill_from_day_model_project_rows", true, "三种实际表行点击、明细变化、清除均验证，并核对落盘下钻维度与键")
	for _, filter := range []struct {
		label string
		n     int
	}{
		{"WorkBuddy", 3}, {"WorkBuddy AI", 3}, {"Antigravity CLI", 5}, {"CodeBuddy CLI", 2}, {"Claude Code", 8}, {"All apps", 23},
	} {
		if err = businessAppFilter(s, filter.label); err != nil {
			return err
		}
		if err = uiWaitRequests(s, filter.n, 8*time.Second); err != nil {
			return err
		}
	}
	for _, app := range []string{"workbuddy", "workbuddy-ai"} {
		var ids []string
		for _, b := range baseline {
			if b.App == app {
				ids = append(ids, b.Record)
			}
		}
		slices.Sort(ids)
		if err = businessCheck(c, "workbuddy_"+app+"_isolated_subagent",
			slices.Equal(ids, []string{"wb-msg-1", "wb-msg-2", "wb-sub-msg-1"}),
			fmt.Sprintf("%s exact record IDs: %v", app, ids)); err != nil {
			return err
		}
	}
	if err = businessCheckAntigravity(s, baseline); err != nil {
		return err
	}
	for _, want := range []identityFact{
		{App: "codebuddy-cli", Session: "cli-session", Record: `["step","m1",1]`, Model: "hy4-preview", Tokens: [4]string{"200", "40", "0", "1000"}, Project: businessProjectC, CWD: businessProjectC},
		{App: "codebuddy-cli", Session: "cli-session", Record: `["step","m1",2]`, Model: "glm-5.3", Tokens: [4]string{"100", "7", "0", "400"}, Project: businessProjectC, CWD: businessProjectC + "/src"},
	} {
		if !slices.Contains(baseline, want) {
			return fmt.Errorf("missing CodeBuddy CLI step and fresh buckets: %+v", want)
		}
	}
	c.check("codebuddy_cli_distinct_steps", true, "2 requests from one message, with fresh input 300, output 47, cache read 1400 and cache write 0")
	trace, err := businessTrace(c)
	if err != nil {
		return err
	}
	if err = businessCheck(c, "antigravity_source_read_stays_inside_acceptance_root",
		slices.ContainsFunc(trace, func(e businessTraceEntry) bool {
			return e.Event == "source_root_read" && e.Agent == "antigravity-cli" &&
				strings.EqualFold(e.Path, filepath.Join(c.Root, "sources", "antigravity-cli"))
		}), "Antigravity CLI trace records only the case's sources/antigravity-cli"); err != nil {
		return err
	}
	if err = businessGoSettings(s, "Data sources"); err != nil {
		return err
	}
	if err = businessSelect(s, "Automatic read interval", "5s", true); err != nil {
		return err
	}
	if err = uiEventually(c.Ctx, 6*time.Second, "5-second interval persisted", func() (bool, error) {
		p, e := loadBusinessSettings(c.Ctx, uiSettingsPath(c))
		return p.CollectIntervalSecs != nil && *p.CollectIntervalSecs == 5, e
	}); err != nil {
		return err
	}
	if err = businessGoSummary(s); err != nil {
		return err
	}
	if err = businessMoveFixture(c.Ctx, claudeLog, filepath.Join(c.Root, "held-claude.jsonl")); err != nil {
		return err
	}
	if _, err = os.Stat(claudeLog); !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("original source remained at %s: %v", claudeLog, err)
	}
	trace, err = businessTrace(c)
	if err != nil {
		return err
	}
	if err = businessWaitNewRound(s, businessTraceCount(trace, "collect_round_start")); err != nil {
		return err
	}
	trace, err = businessTrace(c)
	if err != nil {
		return err
	}
	if err = businessPress(s, "Refresh"); err != nil {
		return err
	}
	if err = businessWaitNewRound(s, businessTraceCount(trace, "collect_round_start")); err != nil {
		return err
	}
	if err = businessConfirmHistory(s, "source_file_deletion_keeps_history", baseline); err != nil {
		return err
	}

	if err = businessGoSettings(s, "Usage data"); err != nil {
		return err
	}
	trace, err = businessTrace(c)
	if err != nil {
		return err
	}
	if err = businessPress(s, "Rescan logs"); err != nil {
		return err
	}
	if err = businessWaitNewRound(s, businessTraceCount(trace, "collect_round_start")); err != nil {
		return err
	}
	if err = businessGoSummary(s); err != nil {
		return err
	}
	if err = businessConfirmHistory(s, "rescan_keeps_history", baseline); err != nil {
		return err
	}
	if err = uiClose(s); err != nil {
		return err
	}
	index := filepath.Join(c.Data, "pricing-index.json")
	if err = businessMoveFixture(c.Ctx, index, filepath.Join(c.Root, "held-pricing-index.json")); err != nil {
		return err
	}
	s, err = c.Start(env)
	if err != nil {
		return err
	}
	if err = businessConfirmHistory(s, "rescan_and_rebuild_keep_history", baseline); err != nil {
		return err
	}
	if _, err = os.Stat(index); err != nil {
		return fmt.Errorf("missing rebuilt price index: %w", err)
	}
	if err = businessRequestSettings(s); err != nil {
		return err
	}
	if err = businessGoSettings(s, "Data sources"); err != nil {
		return err
	}
	if err = businessDisableClaudeSource(s); err != nil {
		return err
	}
	if err = businessGoSummary(s); err != nil {
		return err
	}
	if err = uiWaitHiddenSources(s, 15, "Claude Code"); err != nil {
		return err
	}
	after, err := readIdentityFacts(c.Ctx, businessHistory(c))
	if err != nil {
		return err
	}
	if err = businessCheck(c, "source_disable_keeps_history", reflect.DeepEqual(baseline, after),
		"停用 Claude Code 后图标隐藏，汇总从 23 条减至 15 条，库中 23 条历史逐条未变"); err != nil {
		return err
	}
	if err = s.Capture("ui-identity-history-retained"); err != nil {
		return err
	}
	return uiClose(s)
}

func businessRequestSettings(s *Session) error {
	if err := businessAppFilter(s, "Codex"); err != nil {
		return err
	}
	if err := uiWaitRequests(s, 2, 8*time.Second); err != nil {
		return err
	}
	for _, tc := range []struct{ tier, effort string }{{"Fast", "xhigh"}, {"Standard", "persistent"}} {
		hint := "Speed tier  " + tc.tier + "\nReasoning effort  " + tc.effort
		if err := businessHoverSettings(s, "Claude_Opus_5.5", hint, "codex-settings-"+strings.ToLower(tc.tier)); err != nil {
			return err
		}
	}
	if err := businessAppFilter(s, "Claude Code"); err != nil {
		return err
	}
	if err := uiWaitRequests(s, 8, 8*time.Second); err != nil {
		return err
	}
	if err := businessHoverSettings(s, "claude-opus-5-5", "Speed tier  Fast\nReasoning effort  max", "claude-settings"); err != nil {
		return err
	}
	return businessAppFilter(s, "All apps")
}

func businessHoverSettings(s *Session, raw, hint, capture string) error {
	n, err := businessReveal(s, raw, func(n Node) bool { return n.Description == hint })
	if err != nil {
		return fmt.Errorf("%s request settings: %w", capture, err)
	}
	if err = s.Move(n.Bounds.Center()); err != nil {
		return err
	}
	if _, err = s.Wait(hint); err != nil {
		return err
	}
	if err = s.Capture(capture); err != nil {
		return err
	}
	if err = s.Move(10, 10); err != nil {
		return err
	}
	return s.WaitGone(hint)
}

func businessDisableClaudeSource(s *Session) error {
	// The switch exposes an optimistic value while SettingsController is saving.
	// Wait for it to be re-enabled before opening the file that is replaced on Windows.
	if err := uiSourceToggle(s, "Claude Code", false); err != nil {
		return err
	}
	c := s.Case
	return uiEventually(c.Ctx, 7*time.Second, "Claude source is disabled on disk", func() (bool, error) {
		p, e := loadBusinessSettings(c.Ctx, uiSettingsPath(c))
		return !p.SourceConfig(model.ClaudeCode).Enabled, e
	})
}

func businessIdentityLegacy(c *Case) (err error) {
	defer businessFailureEvidence(c, &err)
	// Seed the original model DTO with no model_key_version marker. A window
	// has to resolve it before scrolling to a row beyond the first page.
	if err := uiSeed(c, func(pref *settings.Settings) {
		pref.UI.ViewFilters = &settings.ViewFilters{Agent: "all", By: "model", RollupsMode: "auto",
			Drill: &settings.EventDrill{Type: "model", Key: "Claude_Opus_5.5", Label: "Legacy model"}}
	}); err != nil {
		return err
	}
	if err := writeLegacyDrillFixture(c.Root); err != nil {
		return err
	}
	s, err := c.Start()
	if err != nil {
		return err
	}
	if err = uiWaitRequests(s, 219, 15*time.Second); err != nil {
		return err
	}
	if err = businessWaitDrill(c, "model", "anthropic/claudeopus55"); err != nil {
		return err
	}
	row, err := businessFindRow(s, "Request details", "migrated Opus request past row 200", func(r businessTableRow) bool {
		return slices.Contains(r.Text, "Claude_Opus_5.5") && slices.Contains(r.Text, "2026-10-01 00:00:00") &&
			slices.Contains(r.Text, "1,300")
	})
	if err != nil {
		return err
	}
	c.Record("oldest_migrated_request", row.Text)
	if err = s.Capture("migrated-model-second-page"); err != nil {
		return err
	}
	c.Prove("saved_model_drill_migration", "v1 模型过滤 DTO 在实窗改写为 anthropic/claudeopus55，滚动到明细第 2 页仍沿用新键，筛中的最早第 216 条保留原拼写")
	return uiClose(s)
}

func businessWaitDrill(c *Case, kind, key string) error {
	return uiEventually(c.Ctx, 6*time.Second, "persisted "+kind+" drill "+key, func() (bool, error) {
		p, err := loadBusinessSettings(c.Ctx, uiSettingsPath(c))
		if err != nil || p.UI == nil || p.UI.ViewFilters == nil {
			return false, err
		}
		d := p.UI.ViewFilters.Drill
		if kind == "" {
			return d == nil, nil
		}
		return d != nil && d.Type == kind && d.Key == key && p.UI.ViewFilters.ModelKeyVersion != nil &&
			*p.UI.ViewFilters.ModelKeyVersion == 1, nil
	})
}

func businessExerciseDrill(s *Session, row businessTableRow, kind, key string, rawModels ...string) error {
	if err := businessActivateRow(s, row.Node); err != nil {
		return err
	}
	if err := businessWaitDrill(s.Case, kind, key); err != nil {
		return err
	}
	for _, label := range rawModels {
		if _, err := businessFindRow(s, "Request details", label, func(r businessTableRow) bool {
			return slices.Contains(r.Text, label)
		}); err != nil {
			return err
		}
	}
	if err := businessPress(s, "Clear drilldown"); err != nil {
		return err
	}
	return businessWaitDrill(s.Case, "", "")
}

func businessWaitNewRound(s *Session, before int) error {
	return uiEventually(s.Case.Ctx, 13*time.Second, "backend collection after fixture change", func() (bool, error) {
		trace, err := businessTrace(s.Case)
		if err != nil || businessTraceCount(trace, "collect_round_start") <= before {
			return false, err
		}
		nodes, err := s.Tree()
		complete := businessExactLabels(nodes, "Updated") || businessExactLabels(nodes, "Updated · partial issues") ||
			slices.ContainsFunc(nodes, func(n Node) bool {
				return n.Role == "button" && n.Label == "Rescan logs" && !slices.Contains(n.States, "disabled")
			})
		return complete, err
	})
}

func businessCheckAntigravity(s *Session, facts []identityFact) error {
	exp := []struct {
		session, record, model, project string
		tokens                          [4]string
	}{
		{"agy-fixture-main", "1", "synthetic-agy-model-high", businessProjectC, [4]string{"40", "20", "0", "10"}},
		{"agy-fixture-main", "3", "synthetic-agy-model-high", businessProjectC, [4]string{"9", "2", "0", "3"}},
		{"agy-fixture-main", "4", "agy-fixture-explicit", businessProjectC, [4]string{"31", "5", "0", "2"}},
		{"agy-fixture-child", "0", "unknown", businessProjectC, [4]string{"13", "7", "0", "11"}},
		{"agy-fixture-unmapped", "0", "agy-fixture-explicit", "", [4]string{"17", "4", "5", "0"}},
	}
	for _, want := range exp {
		if !slices.ContainsFunc(facts, func(f identityFact) bool {
			return f.App == "antigravity-cli" && f.Session == want.session && f.Record == want.record &&
				f.Model == want.model && f.Project == want.project && f.Tokens == want.tokens &&
				(want.project != "" || f.CWD == "")
		}) {
			return fmt.Errorf("Antigravity step fact %s/%s did not match %v", want.session, want.record, want)
		}
	}
	if err := businessAppFilter(s, "Antigravity CLI"); err != nil {
		return err
	}
	if err := uiWaitRequests(s, 5, 8*time.Second); err != nil {
		return err
	}
	if err := businessGroupBy(s, "By model", "Usage by model"); err != nil {
		return err
	}
	unknown, err := businessGroup(s, "unknown", 1)
	if err != nil {
		return err
	}
	if !slices.Contains(unknown.Text, "Unknown") {
		return fmt.Errorf("Antigravity unknown model unexpectedly priced: %v", unknown.Text)
	}
	if err := businessGroupBy(s, "By project", "Usage by project"); err != nil {
		return err
	}
	project, err := businessGroup(s, model.UnknownProject, 1)
	if err != nil {
		return err
	}
	if err = businessExerciseDrill(s, project, "project", model.UnknownProject, "agy-fixture-explicit"); err != nil {
		return err
	}
	s.Case.check("antigravity_step_usage_and_unknown_are_preserved", true, "5 条真实模型/系统步骤逐条核销四桶，未知模型不被同名价表计价，未映射项目真实下钻仍含请求")
	if err := businessAppFilter(s, "All apps"); err != nil {
		return err
	}
	return uiWaitRequests(s, 23, 8*time.Second)
}

func businessConfirmHistory(s *Session, check string, before []identityFact) error {
	if err := uiWaitRequests(s, len(before), 12*time.Second); err != nil {
		return err
	}
	after, err := readIdentityFacts(s.Case.Ctx, businessHistory(s.Case))
	if err != nil {
		return err
	}
	return businessCheck(s.Case, check, reflect.DeepEqual(before, after),
		fmt.Sprintf("真实界面 %d 条，SQLite 全部请求键、项目、原模型和四桶未改变", len(before)))
}
