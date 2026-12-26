package golden

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/ywltby/tokenscope/internal/core/acceptance"
	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/collectionstatus"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/query"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/core/settings"
	"github.com/ywltby/tokenscope/internal/core/source/discovery"
	"github.com/ywltby/tokenscope/internal/core/timeutil"
)

const WorkspaceMarker = "<WORKSPACE_ROOT>"

type sourcePlan struct {
	Agent         model.AgentKind `json:"agent"`
	Path          string          `json:"path"`
	ClaudeMapping string          `json:"claude_mapping,omitempty"`
}

type importPlan struct {
	Path     string `json:"path"`
	Timezone string `json:"timezone"`
}

type queryPlan struct {
	Name         string             `json:"name"`
	By           aggregate.GroupBy  `json:"by"`
	Agent        *model.AgentKind   `json:"agent"`
	Timezone     *string            `json:"timezone"`
	Days         *uint32            `json:"days"`
	RollingHours *uint32            `json:"rolling_hours"`
	From         *string            `json:"from"`
	To           *string            `json:"to"`
	StartAt      *string            `json:"start_at"`
	EndAt        *string            `json:"end_at"`
	UntilNow     bool               `json:"until_now"`
	Rollups      report.RollupsMode `json:"rollups"`
	Drills       []drillPlan        `json:"drills"`
}

type drillPlan struct {
	Name    string  `json:"name"`
	Model   *string `json:"model"`
	Project *string `json:"project"`
	Day     *string `json:"day"`
}

type inputPlan struct {
	Sources    []sourcePlan `json:"sources"`
	CCSImports []importPlan `json:"ccs_imports"`
	Queries    []queryPlan  `json:"queries"`
}

type eventEvidence struct {
	PricingRevision      string                      `json:"pricing_revision"`
	Rows                 []query.EventRow            `json:"rows"`
	Total                uint64                      `json:"total"`
	Warnings             []string                    `json:"warnings"`
	ModelFilterMigration *query.ModelFilterMigration `json:"model_filter_migration,omitempty"`
}

type queryEvidence struct {
	Summary report.SummaryReport     `json:"summary"`
	Events  eventEvidence            `json:"events"`
	Drills  map[string]eventEvidence `json:"drills"`
}

type Evidence struct {
	Queries      map[string]queryEvidence `json:"queries"`
	Pricing      report.PricingView       `json:"pricing"`
	SourceStatus []report.SourceStatus    `json:"source_status"`
	History      map[string]any           `json:"history"`
}

func fixturePath(root, rel string) (string, error) {
	if !fs.ValidPath(rel) || rel == "." || strings.ContainsAny(rel, ":\\\x00") {
		return "", fmt.Errorf("fixture path must be a portable workspace-relative path: %q", rel)
	}
	return filepath.Join(root, filepath.FromSlash(rel)), nil
}

func readPlan(root string) (inputPlan, error) {
	var p inputPlan
	f, err := os.Open(filepath.Join(root, "oracle-input.json"))
	if err != nil {
		return p, err
	}
	defer f.Close()
	d := json.NewDecoder(f)
	d.DisallowUnknownFields()
	if err := d.Decode(&p); err != nil {
		return p, err
	}
	if err := d.Decode(new(any)); err != io.EOF {
		return p, errors.New("extra input after fixture manifest")
	}
	if len(p.Queries) == 0 {
		return p, errors.New("fixture manifest is missing queries")
	}
	names := map[string]bool{}
	for _, q := range p.Queries {
		if q.Name == "" || names[q.Name] {
			return p, fmt.Errorf("empty or duplicate query name %q", q.Name)
		}
		names[q.Name] = true
		d := map[string]bool{}
		for _, drill := range q.Drills {
			if drill.Name == "" || d[drill.Name] {
				return p, fmt.Errorf("empty or duplicate drill name %q in %q", drill.Name, q.Name)
			}
			d[drill.Name] = true
		}
	}
	return p, nil
}

func materializeSources(root string, input []sourcePlan) ([]sourcePlan, []report.SourcePlan, settings.Settings, discovery.Context, error) {
	s := settings.Default()
	s.Sources = settings.AgentSources{Claude: &settings.SourceConfig{Enabled: true}, Codex: &settings.SourceConfig{Enabled: true},
		WorkBuddy: &settings.SourceConfig{Enabled: true}, WorkBuddyAI: &settings.SourceConfig{Enabled: true},
		AntigravityCLI: &settings.SourceConfig{Enabled: true}, CodeBuddyCLI: &settings.SourceConfig{Enabled: true}, DeepSeekHarness: &settings.SourceConfig{Enabled: true}}
	ctx := discovery.Context{Home: filepath.Join(root, "fixture-home"), AcceptanceRoot: root, Env: discovery.StartupEnv{AcceptanceIsolated: true}}
	sources := make([]sourcePlan, 0, len(input))
	plans := make([]report.SourcePlan, 0, len(input))
	for _, x := range input {
		if _, err := model.ParseAgentKind(x.Agent.String()); err != nil {
			return nil, nil, s, ctx, err
		}
		r, err := fixturePath(root, x.Path)
		if err != nil {
			return nil, nil, s, ctx, err
		}
		x.Path = r
		if x.ClaudeMapping != "" {
			x.ClaudeMapping, err = fixturePath(root, x.ClaudeMapping)
			if err != nil || x.Agent != model.ClaudeCode {
				return nil, nil, s, ctx, fmt.Errorf("invalid Claude mapping: %s", x.ClaudeMapping)
			}
		}
		var a *settings.SourceConfig
		switch x.Agent {
		case model.ClaudeCode:
			a = s.Sources.Claude
		case model.Codex:
			a = s.Sources.Codex
		case model.WorkBuddy:
			a = s.Sources.WorkBuddy
		case model.WorkBuddyAI:
			a = s.Sources.WorkBuddyAI
		case model.AntigravityCLI:
			a = s.Sources.AntigravityCLI
		case model.CodeBuddyCLI:
			a = s.Sources.CodeBuddyCLI
		case model.DeepSeekHarness:
			a = s.Sources.DeepSeekHarness
		default:
			return nil, nil, s, ctx, fmt.Errorf("source %q is outside the v0.11 parity contract", x.Agent)
		}
		a.AdditionalPaths = append(a.AdditionalPaths, settings.AdditionalSourcePath{Path: r, Enabled: true})
		sources = append(sources, x)
		plans = append(plans, report.SourcePlan{Agent: x.Agent, Root: r, ClaudeMapping: x.ClaudeMapping})
	}
	return sources, plans, s, ctx, nil
}

func allPages(ctx context.Context, service *report.Service, id string, f query.EventFilter) (eventEvidence, error) {
	want := 2
	f.Limit = &want
	out := eventEvidence{Rows: []query.EventRow{}}
	cursors := make(map[string]bool)
	for page := 0; ; page++ {
		p, err := service.QueryEvents(ctx, id, f)
		if err != nil {
			return out, err
		}
		if p.QueryID != id {
			return out, errors.New("query page escaped its own query")
		}
		if page == 0 {
			out.PricingRevision, out.Total, out.Warnings, out.ModelFilterMigration = p.PricingRevision, p.Total, p.Warnings, p.ModelFilterMigration
		} else if p.PricingRevision != out.PricingRevision || p.Total != out.Total || !reflect.DeepEqual(out.Warnings, p.Warnings) || !reflect.DeepEqual(out.ModelFilterMigration, p.ModelFilterMigration) {
			return out, errors.New("native page metadata changed in one query")
		}
		for _, row := range p.Rows {
			if row.Cursor == "" || cursors[row.Cursor] {
				return out, errors.New("missing or repeated native cursor")
			}
			cursors[row.Cursor] = true
		}
		out.Rows = append(out.Rows, p.Rows...)
		if n := uint64(len(out.Rows)); n == out.Total {
			return out, nil
		} else if n > out.Total || len(p.Rows) == 0 {
			return out, errors.New("native pagination ended before its declared total")
		}
		before := p.Rows[len(p.Rows)-1].Cursor
		f.Before = &before
	}
}

func oneQuery(ctx context.Context, service *report.Service, opts report.SummaryOptions, qp queryPlan) (queryEvidence, error) {
	opts.By, opts.Agent, opts.Rollups = qp.By, qp.Agent, qp.Rollups
	switch opts.By {
	case aggregate.ByDay, aggregate.ByModel, aggregate.ByProject, aggregate.ByAgent:
	default:
		return queryEvidence{}, fmt.Errorf("unknown query dimension %q", opts.By)
	}
	if qp.Agent != nil {
		if _, err := model.ParseAgentKind(qp.Agent.String()); err != nil {
			return queryEvidence{}, err
		}
	}
	if qp.Timezone != nil {
		opts.Timezone = qp.Timezone
	}
	opts.Range = timeutil.QueryRangeOptions{Days: qp.Days, RollingHours: qp.RollingHours, From: qp.From, To: qp.To, StartAt: qp.StartAt, EndAt: qp.EndAt, UntilNow: qp.UntilNow}
	h, err := service.QueryBegin(ctx, opts, true)
	if err != nil {
		return queryEvidence{}, err
	}
	defer service.Release(h.QueryID)
	s, err := service.QuerySummary(ctx, h.QueryID)
	if err != nil {
		return queryEvidence{}, err
	}
	p, err := allPages(ctx, service, h.QueryID, query.EventFilter{})
	if err != nil {
		return queryEvidence{}, err
	}
	d := make(map[string]eventEvidence, len(qp.Drills))
	for _, drill := range qp.Drills {
		d[drill.Name], err = allPages(ctx, service, h.QueryID, query.EventFilter{Model: drill.Model, Project: drill.Project, Day: drill.Day})
		if err != nil {
			return queryEvidence{}, fmt.Errorf("drill %q: %w", drill.Name, err)
		}
	}
	return queryEvidence{Summary: s, Events: p, Drills: d}, nil
}

// sortPricingEntries is only for golden evidence. It is not used by report's
// pricing view or by the comparator. Each complete entry is the stable key.
func sortPricingEntries(out *report.PricingView) error {
	type decorated struct {
		i   int
		key string
	}
	order := make([]decorated, 0, len(out.Entries))
	for i, e := range out.Entries {
		raw, err := json.Marshal(e)
		if err != nil {
			return err
		}
		var object any
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		if err = dec.Decode(&object); err != nil {
			return err
		}
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		if err = enc.Encode(object); err != nil {
			return err
		}
		order = append(order, decorated{i, buf.String()})
	}
	slices.SortStableFunc(order, func(a, b decorated) int { return strings.Compare(a.key, b.key) })
	before := slices.Clone(out.Entries)
	for i, e := range order {
		out.Entries[i] = before[e.i]
	}
	return nil
}

// ExportWorkspace runs the Go product APIs against an account-independent
// synthetic tree. The caller owns the workspace and its Recycle Bin cleanup.
func ExportWorkspace(ctx context.Context, root string, at time.Time, tz string) (Evidence, error) {
	if !filepath.IsAbs(root) || at.IsZero() || tz == "" {
		return Evidence{}, errors.New("golden export requires an absolute fixture root, explicit as_of and timezone")
	}
	guard, err := acceptance.ValidateAcceptanceEnv(root, "", acceptance.BeforeSpawn)
	if err != nil {
		return Evidence{}, err
	}
	root = guard.Root
	p, err := readPlan(root)
	if err != nil {
		return Evidence{}, err
	}
	sources, plans, settings, discovery, err := materializeSources(root, p.Sources)
	if err != nil {
		return Evidence{}, err
	}
	data := filepath.Join(root, "data")
	if st, err := os.Stat(data); err != nil || !st.IsDir() {
		return Evidence{}, errors.New("fixture does not contain its own data directory")
	}
	w, err := historyWitnesses(root, sources)
	if err != nil {
		return Evidence{}, err
	}
	// Ordinary-mode junction behavior is tested only on links materialized
	// from a fully validated synthetic workspace. Acceptance mode itself
	// still rejects any preexisting reparse point or hardlink.
	scope := root
	withJunction, err := MaterializeFixtureJunctions(ctx, root)
	if err != nil {
		return Evidence{}, err
	}
	if withJunction {
		scope = ""
		discovery.AcceptanceRoot = ""
		discovery.Env.AcceptanceIsolated = false
	}
	out := Evidence{Queries: make(map[string]queryEvidence, len(p.Queries))}
	statement := report.SummaryOptions{DataDir: data, Discovery: &discovery, Settings: settings, AcceptanceRoot: scope, SourcePlans: plans, AsOf: at, Timezone: &tz}
	out.SourceStatus, err = report.SourceStatuses(ctx, report.SummaryOptions{Discovery: &discovery, Settings: settings})
	if err != nil {
		return Evidence{}, err
	}
	// Keep the v0.11 differential contract scoped to the five agents that
	// produced the archived Rust evidence. Database-backed later sources and
	// the separately authorized legacy IDE source are outside that contract.
	out.SourceStatus = slices.DeleteFunc(out.SourceStatus, func(row report.SourceStatus) bool {
		return row.Agent == model.MiMo || row.Agent == model.ZCode || row.Agent == model.AntigravityIDE ||
			row.Agent == model.Qoder || row.Agent == model.QoderCN || row.Agent == model.OpenCode ||
			row.Agent == model.DeepSeekHarness && !slices.ContainsFunc(plans, func(p report.SourcePlan) bool { return p.Agent == row.Agent })
	})
	out.Pricing, err = report.PricingViewFor(ctx, statement)
	if err != nil {
		return Evidence{}, err
	}
	if err = sortPricingEntries(&out.Pricing); err != nil {
		return Evidence{}, err
	}
	historyPath := filepath.Join(data, "history.db")
	if err = importFixtures(ctx, root, historyPath, p.CCSImports, at); err != nil {
		return Evidence{}, err
	}
	service := report.NewService(report.ServiceConfig{Tracker: collectionstatus.New(), Clock: func() time.Time { return at }})
	defer service.Close()
	for _, q := range p.Queries {
		out.Queries[q.Name], err = oneQuery(ctx, service, statement, q)
		if err != nil {
			return Evidence{}, fmt.Errorf("query %q: %w", q.Name, err)
		}
	}
	if err = service.Close(); err != nil {
		return Evidence{}, err
	}
	out.History, err = exportHistory(ctx, historyPath, filepath.Join(root, "seed", "history.db"), w)
	return out, err
}
