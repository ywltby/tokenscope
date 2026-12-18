package golden

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/source"
	"github.com/ywltby/tokenscope/internal/core/source/antigravity"
	"github.com/ywltby/tokenscope/internal/core/source/claude"
	"github.com/ywltby/tokenscope/internal/core/source/codebuddy"
	"github.com/ywltby/tokenscope/internal/core/source/codex"
	"github.com/ywltby/tokenscope/internal/core/source/deepseekharness"
	"github.com/ywltby/tokenscope/internal/core/source/discovery"
	"github.com/ywltby/tokenscope/internal/core/source/workbuddy"
)

type nativeWitness struct{ app, canonical string }
type nativeWitnesses map[string]nativeWitness

func (w nativeWitnesses) store(app model.AgentKind, raw, canonical string) error {
	v := nativeWitness{app.String(), canonical}
	if prior, exists := w[raw]; exists && prior != v {
		return fmt.Errorf("raw key has contradictory witnesses: %q", raw)
	}
	w[raw] = v
	return nil
}

func (w nativeWitnesses) add(raw, stable model.UsageEvent) error {
	if !filepath.IsAbs(raw.SourcePath) || !strings.HasPrefix(stable.SourcePath, WorkspaceMarker+"/") {
		return errors.New("invalid native witness roots")
	}
	if err := w.store(raw.Agent, raw.NativeSourceKey(), stable.NativeSourceKey()); err != nil {
		return err
	}
	switch {
	case raw.CodexLegacyOrigin == nil && stable.CodexLegacyOrigin == nil:
		return nil
	case raw.CodexLegacyOrigin == nil || stable.CodexLegacyOrigin == nil:
		return errors.New("native and canonical Codex mirror must both be present")
	default:
		return w.store(raw.Agent, *raw.CodexLegacyOrigin, *stable.CodexLegacyOrigin)
	}
}

func (w nativeWitnesses) attest(app, raw string) (string, error) {
	if v, ok := w[raw]; ok && app == v.app {
		return v.canonical, nil
	}
	return "", fmt.Errorf("no matching raw %s native key in the fixture's original observations: %q", app, raw)
}

func workspaceLabel(root, path string) (string, error) {
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("native observation is not absolute: %q", path)
	}
	rel, err := filepath.Rel(root, path)
	if err != nil || rel == "." || !filepath.IsLocal(rel) || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("native observation escapes fixture: %q", path)
	}
	return WorkspaceMarker + "/" + filepath.ToSlash(rel), nil
}

func observeNativeFile(root, path, inputPath string, spec sourcePlan, ag *antigravity.Adapter, w nativeWitnesses) error {
	var original, stable source.FileParse
	var err error
	if ag != nil || spec.Agent == model.DeepSeekHarness {
		if ag != nil {
			original, err = ag.ParseFile(path)
		} else {
			f, openErr := deepseekharness.OpenInput(inputPath, spec.Path, root)
			if openErr != nil {
				return openErr
			}
			defer f.Close()
			key, scopeErr := discovery.ScopedPath(path, root)
			if scopeErr != nil {
				return scopeErr
			}
			original, err = deepseekharness.Parse(f, strings.ToLower(key))
		}
		if err != nil {
			return err
		}
		for _, event := range original.Events {
			normalized := event
			normalized.SourcePath, err = workspaceLabel(root, event.SourcePath)
			if err != nil {
				return err
			}
			stable.Events = append(stable.Events, normalized)
		}
	} else {
		f, err := source.OpenInput(inputPath, root)
		if err != nil {
			return err
		}
		defer f.Close()
		data, err := io.ReadAll(f)
		if err != nil {
			return err
		}
		project := spec.Path
		switch spec.Agent {
		case model.ClaudeCode:
			var mapping *claude.ProjectMapping
			if spec.ClaudeMapping != "" {
				mapping = claude.LoadProjectMappingScoped(spec.ClaudeMapping, root)
			}
			original, err = claude.Parse(bytes.NewReader(data), path, project, mapping)
		case model.Codex:
			original, err = codex.Parse(bytes.NewReader(data), path)
		case model.CodeBuddyCLI:
			original, err = codebuddy.Parse(bytes.NewReader(data), path, project)
		case model.WorkBuddy, model.WorkBuddyAI:
			original, err = workbuddy.Parse(bytes.NewReader(data), path, workbuddy.Options{App: spec.Agent, ProjectsRoot: project})
		}
		if err != nil {
			return err
		}
		if spec.Agent == model.Codex {
			label, err := workspaceLabel(root, path)
			if err != nil {
				return err
			}
			stable, err = codex.Parse(bytes.NewReader(data), label)
			if err != nil {
				return err
			}
		} else {
			for _, event := range original.Events {
				label, err := workspaceLabel(root, event.SourcePath)
				if err != nil {
					return err
				}
				event.SourcePath = label
				stable.Events = append(stable.Events, event)
			}
		}
	}
	if len(original.Events) != len(stable.Events) {
		return errors.New("changing path label changed number of observations")
	}
	for i, r := range original.Events {
		s := stable.Events[i]
		if r.Agent != s.Agent || r.Line != s.Line || !r.TS.Equal(s.TS) || r.Model != s.Model || r.RecordID != s.RecordID || r.SessionID != s.SessionID || r.TokenCounts() != s.TokenCounts() {
			return errors.New("changing path label changed original observation")
		}
		if err := w.add(r, s); err != nil {
			return err
		}
	}
	return nil
}

func historyWitnesses(root string, plans []sourcePlan) (nativeWitnesses, error) {
	w := make(nativeWitnesses)
	for _, p := range plans {
		ledger := discovery.NewDirVisitLedger(true)
		var found discovery.WalkResult
		var ag *antigravity.Adapter
		switch p.Agent {
		case model.ClaudeCode:
			found = claude.Discover(p.Path, ledger, root)
		case model.Codex:
			found = codex.Discover([]string{p.Path}, ledger, root)
		case model.DeepSeekHarness:
			found.Files, _, found.Diagnostics = deepseekharness.Discover(p.Path, root)
		case model.CodeBuddyCLI:
			found = codebuddy.Discover(p.Path, ledger, root)
		case model.WorkBuddy, model.WorkBuddyAI:
			found = workbuddy.Discover(workbuddy.Options{App: p.Agent, ProjectsRoot: p.Path}, ledger, root)
		case model.AntigravityCLI:
			ag = antigravity.NewAdapter(p.Path, root, antigravity.LoadWorkspace(p.Path, root))
			found = ag.Discover(ledger)
		}
		for _, path := range found.Files {
			if err := observeNativeFile(root, path, path, p, ag, w); err != nil {
				return nil, fmt.Errorf("observe %s: %w", path, err)
			}
		}
	}
	return w, nil
}
