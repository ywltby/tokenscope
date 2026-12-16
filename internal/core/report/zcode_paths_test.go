package report

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/settings"
	"github.com/ywltby/tokenscope/internal/core/source/discovery"
	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestZCodeCollectionExcludesOwnedAndInactiveCandidates(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	data := filepath.Join(root, "owned")
	inside := filepath.Join(data, "subdir", "db.sqlite")
	sibling := filepath.Join(root, "owned-sibling", "db.sqlite")
	for _, file := range []string{inside, sibling} {
		if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte("metadata fixture"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, scope := range []string{"", root} {
		for _, explicit := range []bool{false, true} {
			opts := SummaryOptions{DataDir: data, AcceptanceRoot: scope}
			cfg := discovery.Context{AcceptanceRoot: scope, DefaultRoots: map[model.AgentKind][]string{model.ZCode: {inside, sibling}}}
			opts.Discovery = &cfg
			if explicit {
				opts.SourcePlans = []SourcePlan{{Agent: model.ZCode, Root: inside}, {Agent: model.ZCode, Root: sibling}}
			}
			for _, enabled := range []bool{true, false} {
				source := settings.DefaultSourceConfig()
				source.Enabled = enabled
				opts.Settings.Sources.ZCode = &source
				stage, err := listSourceClaims(t.Context(), resolvedSources(opts), scope)
				if err != nil {
					t.Fatal(err)
				}
				for i, row := range stage.Resolved.Roots {
					want := row.DisplayPath == sibling && enabled
					if row.SelectedForCollection() != want || len(stage.Attribution.FilesByRoot[i]) != boolCount(want) {
						t.Errorf("explicit=%t isolated=%t enabled=%t row=%+v claims=%v", explicit, scope != "", enabled, row, stage.Attribution.FilesByRoot[i])
					}
				}
			}
		}
	}
}

func boolCount(b bool) int {
	if b {
		return 1
	}
	return 0
}

func TestZCodeExplicitPlanQuarantinesCrossAppRootOnlyWhenEnabled(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	db := filepath.Join(root, "usage.sqlite")
	if err := os.WriteFile(db, []byte("metadata fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	opts := SummaryOptions{DataDir: filepath.Join(root, "state"), SourcePlans: []SourcePlan{{Agent: model.Codex, Root: root}, {Agent: model.ZCode, Root: db}}}
	for _, enabled := range []bool{true, false} {
		cfg := settings.DefaultSourceConfig()
		cfg.Enabled = enabled
		opts.Settings.Sources.ZCode = &cfg
		rows := resolvedSources(opts).Roots
		for _, row := range rows {
			if (row.ConflictWith != "") != enabled || row.SelectedForCollection() != (!enabled && row.App == model.Codex) {
				t.Errorf("enabled=%t cross-agent plan row=%+v", enabled, row)
			}
		}
	}
}
