package views

import (
	"bufio"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ywltby/tokenscope/internal/testutil"
)

// Frozen from REQUIRED_CONTRACTS in v0.11.0, in its original order.
// Each ID still requires both a native test witness and a real-window observation.
var frozenLegacyContractIDs = [...]string{
	"ui_refresh_lifecycle",
	"ui_refresh_clock",
	"large_pricing_does_not_block_settings_navigation",
	"pricing_scroll_refresh_preserves_position",
	"token_colors_customize_persist_and_reset",
	"empty_unknown_partial_have_correct_content",
	"settings_failure_retry_restores_all_controls",
	"saved_settings_survive_delayed_read",
	"partial_sync_exposes_actionable_retry",
	"expired_query_recovers_as_one_new_batch",
	"keyboard_triggers_expose_value_and_description",
	"popover_stays_visible_at_four_viewport_edges",
	"date_outer_surface_matches_contract",
	"reduced_motion_preserves_controls_and_layout",
	"chart_scroll_and_zoom_survive_supported_updates",
	"ui_chart_transition_preserves_animation",
	"model_chart_readable_rows",
	"segmented_cold_start_highlight",
	"real_app_scroll_keeps_navigation_visible",
	"prepaint_theme_has_correct_canvas",
	"source_save_rejected_error_is_row_scoped",
	"source_paths_management_contract",
	"close_action_write_failure_rolls_back_to_confirmed",
	"late_failed_settings_read_does_not_downgrade_saved",
	"source_status_failure_recovers_without_losing_summary",
	"pricing_banner_distinguishes_dto_states",
	"privacy_no_business_effects_before_acceptance",
	"privacy_denied_ipc_has_no_filesystem_or_network_effect",
	"ui_adjustment_shapes",
	"ui_date_keyboard_matrix",
	"settings_about_contract",
	"summary_chart_survives_hidden_rebuild",
	"cost_cell_layout_not_concatenated",
	"cost_display_consolidation",
	"rollup_drilldown_rows",
	"confirmed_model_stats_grouping",
	"saved_model_drill_migration",
	"ui_control_material",
	"boot_stall_recovery",
}

func TestNativeContractLedgerMatchesFrozenLegacyIDs(t *testing.T) {
	root := testutil.CheckoutRoot(t)
	if len(frozenLegacyContractIDs) != 39 {
		t.Fatal("want 39 frozen legacy contracts")
	}
	var got []string
	manifest, err := os.Open("interaction-contracts.tsv")
	if err != nil {
		t.Fatal(err)
	}
	defer manifest.Close()
	scan := bufio.NewScanner(manifest)
	for scan.Scan() {
		row := strings.Split(scan.Text(), "\t")
		if len(row) != 3 || row[2] == "" {
			t.Fatalf("invalid ledger row: %q", scan.Text())
		}
		got = append(got, row[0])
		for _, test := range strings.Split(row[1], ";") {
			pkg, name, ok := strings.Cut(test, ":")
			if !ok || !declaresTest(t, filepath.Join(root, filepath.FromSlash(pkg)), name) {
				t.Errorf("%s refers to missing test %s", row[0], test)
			}
		}
	}
	if err := scan.Err(); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(frozenLegacyContractIDs[:], got) {
		t.Fatalf("ledger entries differ from frozen IDs: %v", got)
	}
}

func declaresTest(t *testing.T, dir, name string) bool {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "*_test.go"))
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range files {
		f, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			if f, ok := d.(*ast.FuncDecl); ok && f.Recv == nil && f.Name.Name == name {
				return true
			}
		}
	}
	return false
}
