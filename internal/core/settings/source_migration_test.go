package settings_test

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/settings"
	"github.com/ywltby/tokenscope/internal/testutil"
)

type sourceMigrationFixture struct {
	root, path string
	context    settings.SourceMigrationContext
}

func newSourceMigrationFixture(t *testing.T) sourceMigrationFixture {
	t.Helper()
	root := testutil.RecycledTempDir(t)
	c := settings.SourceMigrationContext{Home: filepath.Join(root, "home"), CWD: filepath.Join(root, "cwd")}
	for _, path := range []string{c.Home, c.CWD} {
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	return sourceMigrationFixture{root: root, path: filepath.Join(root, "settings.toml"), context: c}
}

func (f sourceMigrationFixture) write(t *testing.T, text string) {
	t.Helper()
	writeSettingsFixture(t, f.path, text)
}

func (f sourceMigrationFixture) load(t *testing.T) settings.Settings {
	t.Helper()
	res, err := settings.Load(f.path)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func (f sourceMigrationFixture) body(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(f.path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func (f sourceMigrationFixture) migrate(t *testing.T) settings.SourcePathMigration {
	t.Helper()
	got, err := settings.MigrateSourcePathsWith(f.path, f.context)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func sourceMigrationText(agent, path string, enabled bool) string {
	return fmt.Sprintf("[sources.%s]\nenabled = %t\ndir = %q\n", agent, enabled, path)
}

func assertSourceMigrationNew(t *testing.T, s settings.SourceConfig, enabled bool, paths ...settings.AdditionalSourcePath) {
	t.Helper()
	if s.Enabled != enabled || s.Dir != nil || s.LegacyFormat || !s.AutoDiscover || len(s.ExcludedAutoPaths) != 0 ||
		len(s.AdditionalPaths) != len(paths) || len(paths) > 0 && !reflect.DeepEqual(s.AdditionalPaths, paths) {
		t.Fatalf("source format=%+v; enabled=%v paths=%+v", s, enabled, paths)
	}
}

func TestPortSourcePathsSettingsFormatV8(t *testing.T) {
	t.Run("legacy_empty_dir_migrates_to_new_format_without_additional_entry", func(t *testing.T) {
		f := newSourceMigrationFixture(t)
		f.write(t, sourceMigrationText("claude", "  ", true))
		got := f.migrate(t)
		if !got.Changed || len(got.Converted) != 0 || len(got.OverlapNotes) != 0 {
			t.Fatalf("migration=%+v", got)
		}
		assertSourceMigrationNew(t, f.load(t).SourceConfig(model.ClaudeCode), true)
		if sourceMigrationHasKey(f.body(t), "dir") {
			t.Fatal("legacy dir still written")
		}
	})
	t.Run("legacy_nonempty_dir_migrates_to_additional_path_and_enables_auto_discover", func(t *testing.T) {
		f := newSourceMigrationFixture(t)
		old := filepath.ToSlash(filepath.Join(f.root, "private-logs", "claude"))
		f.write(t, sourceMigrationText("claude", old, true))
		got := f.migrate(t)
		want := []settings.ConvertedSourcePath{{Agent: "claude", OldDir: old, Path: old, Enabled: true}}
		if !got.Changed || !reflect.DeepEqual(got.Converted, want) || len(got.OverlapNotes) != 0 {
			t.Fatalf("migration=%+v want=%+v", got, want)
		}
		assertSourceMigrationNew(t, f.load(t).SourceConfig(model.ClaudeCode), true, settings.AdditionalSourcePath{Path: old, Enabled: true})
		gotBody := f.body(t)
		if !strings.Contains(gotBody, "[[sources.claude.additional_paths]]") || !strings.Contains(gotBody, "auto_discover = true") ||
			!strings.Contains(gotBody, "excluded_auto_paths = []") || sourceMigrationHasKey(gotBody, "dir") {
			t.Fatalf("unexpected disk format: %s", gotBody)
		}
	})
	t.Run("legacy_disabled_source_keeps_disabled_and_migrates_entry", func(t *testing.T) {
		f := newSourceMigrationFixture(t)
		old := filepath.Join(f.root, "disabled")
		f.write(t, sourceMigrationText("codex", old, false))
		got := f.migrate(t)
		want := settings.ConvertedSourcePath{Agent: "codex", OldDir: old, Path: old}
		if !got.Changed || len(got.Converted) != 1 || got.Converted[0] != want {
			t.Fatalf("migration=%+v want=%+v", got, want)
		}
		assertSourceMigrationNew(t, f.load(t).SourceConfig(model.Codex), false, settings.AdditionalSourcePath{Path: old})
	})
	t.Run("new_format_fields_present_means_dir_ignored_and_no_migration", func(t *testing.T) {
		for _, key := range []string{"auto_discover = false", "excluded_auto_paths = []"} {
			t.Run(key, func(t *testing.T) {
				f := newSourceMigrationFixture(t)
				before := sourceMigrationText("claude", filepath.Join(f.root, "ignored"), true) + key + "\n"
				f.write(t, before)
				if f.load(t).SourceConfig(model.ClaudeCode).LegacyFormat || f.migrate(t).Changed || f.body(t) != before {
					t.Fatal("explicit new fields were not respected")
				}
			})
		}
	})
	t.Run("explicit_empty_additional_paths_is_new_format_and_not_migrated", func(t *testing.T) {
		f := newSourceMigrationFixture(t)
		before := sourceMigrationText("claude", filepath.Join(f.root, "ignored"), true) + "additional_paths = []\n"
		f.write(t, before)
		if f.load(t).SourceConfig(model.ClaudeCode).LegacyFormat || f.migrate(t).Changed || f.body(t) != before {
			t.Fatal("explicit empty new array was not respected")
		}
	})
	t.Run("migration_is_idempotent_and_load_never_rewrites", func(t *testing.T) {
		f := newSourceMigrationFixture(t)
		old := sourceMigrationText("claude", filepath.Join(f.root, "legacy"), true)
		f.write(t, old)
		if !f.load(t).SourceConfig(model.ClaudeCode).LegacyFormat || f.body(t) != old {
			t.Fatal("read must be legacy-compatible without writing")
		}
		if !f.migrate(t).Changed {
			t.Fatal("legacy file not migrated")
		}
		written := f.body(t)
		second := f.migrate(t)
		if second.Changed || len(second.Converted) != 0 || len(second.OverlapNotes) != 0 || f.body(t) != written {
			t.Fatalf("second migration %+v rewrote original result", second)
		}
	})
	t.Run("migration_preserves_every_other_field", func(t *testing.T) {
		f := newSourceMigrationFixture(t)
		text := "privacy_policy_accepted = true\nprice_auto_sync = false\nclose_action = \"minimize\"\ntimezone = \"UTC\"\ncollect_interval_secs = 30\nlanguage = \"zh-CN\"\n" +
			sourceMigrationText("claude", filepath.Join(f.root, "legacy"), true) + "\n[sources.codex]\nenabled = false\n"
		f.write(t, text)
		want := f.load(t)
		if !f.migrate(t).Changed {
			t.Fatal("missing migration")
		}
		got := f.load(t)
		assertSourceMigrationNew(t, got.SourceConfig(model.ClaudeCode), true, settings.AdditionalSourcePath{Path: filepath.Join(f.root, "legacy"), Enabled: true})
		want.Sources.Claude, got.Sources.Claude = nil, nil
		// Missing / empty optional lists are the same settings value. The
		// complete rewrite materializes explicit empty new-format lists.
		assertSourceMigrationNew(t, got.SourceConfig(model.Codex), false)
		want.Sources.Codex, got.Sources.Codex = nil, nil
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("unrelated fields changed: %+v vs %+v", got, want)
		}
	})
	t.Run("migration_and_update_concurrently_keep_all_fields", func(t *testing.T) {
		f := newSourceMigrationFixture(t)
		old := filepath.Join(f.root, "old")
		f.write(t, sourceMigrationText("claude", old, true))
		entered, release := make(chan struct{}), make(chan struct{})
		writeDone, migrateDone := make(chan error, 1), make(chan error, 1)
		go func() {
			writeDone <- settings.Update(f.path, func(s *settings.Settings) error {
				close(entered)
				<-release
				zone := "UTC"
				s.Timezone = &zone
				return nil
			})
		}()
		select {
		case <-entered:
		case err := <-writeDone:
			t.Fatalf("writer never entered: %v", err)
		}
		go func() {
			_, err := settings.MigrateSourcePathsWith(f.path, f.context)
			migrateDone <- err
		}()
		close(release)
		if err := errors.Join(<-writeDone, <-migrateDone); err != nil {
			t.Fatal(err)
		}
		got := f.load(t)
		if got.Timezone == nil || *got.Timezone != "UTC" {
			t.Fatal("concurrent regular update lost")
		}
		assertSourceMigrationNew(t, got.SourceConfig(model.ClaudeCode), true, settings.AdditionalSourcePath{Path: old, Enabled: true})
	})
	t.Run("update_on_legacy_file_keeps_v1_shape_and_migration_still_converts", func(t *testing.T) {
		f := newSourceMigrationFixture(t)
		old := filepath.Join(f.root, "old")
		f.write(t, sourceMigrationText("claude", old, true))
		if err := settings.Update(f.path, func(s *settings.Settings) error { zone := "UTC"; s.Timezone = &zone; return nil }); err != nil {
			t.Fatal(err)
		}
		body := f.body(t)
		if !sourceMigrationHasKey(body, "dir") || sourceMigrationHasKey(body, "auto_discover") ||
			!f.load(t).SourceConfig(model.ClaudeCode).LegacyFormat {
			t.Fatalf("regular update changed v1 semantics: %s", body)
		}
		if migrated := f.migrate(t); !migrated.Changed || len(migrated.Converted) != 1 {
			t.Fatalf("migration=%+v", migrated)
		}
		got := f.load(t)
		if got.Timezone == nil || *got.Timezone != "UTC" {
			t.Fatal("previous update lost")
		}
		assertSourceMigrationNew(t, got.SourceConfig(model.ClaudeCode), true, settings.AdditionalSourcePath{Path: old, Enabled: true})
	})
	t.Run("legacy_relative_dir_existing_becomes_absolute_additional_path", func(t *testing.T) {
		f := newSourceMigrationFixture(t)
		old := "logs/claude"
		path := filepath.Join(f.context.CWD, filepath.FromSlash(old))
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
		f.write(t, sourceMigrationText("claude", old, true))
		got := f.migrate(t)
		if len(got.Converted) != 1 || got.Converted[0].OldDir != old || !filepath.IsAbs(got.Converted[0].Path) {
			t.Fatalf("converted=%+v", got)
		}
		absolute, err := filepath.EvalSymlinks(path)
		if err != nil || !strings.EqualFold(got.Converted[0].Path, absolute) {
			t.Fatalf("converted=%+v want=%q err=%v", got, absolute, err)
		}
		assertSourceMigrationNew(t, f.load(t).SourceConfig(model.ClaudeCode), true, settings.AdditionalSourcePath{Path: got.Converted[0].Path, Enabled: true})
	})
	t.Run("legacy_relative_dir_missing_fails_and_keeps_file", func(t *testing.T) {
		f := newSourceMigrationFixture(t)
		// Claude could convert successfully; missing Codex must keep both old.
		original := sourceMigrationText("claude", filepath.Join(f.root, "safe"), true) + sourceMigrationText("codex", "logs/missing", true)
		f.write(t, original)
		got, err := settings.MigrateSourcePathsWith(f.path, f.context)
		if err == nil || got.Changed || !strings.Contains(err.Error(), "sources.codex.dir") ||
			!strings.Contains(err.Error(), "不存在") || f.body(t) != original {
			t.Fatalf("unsafe missing relative path changed disk: %+v %v", got, err)
		}
	})
	t.Run("migration_overlap_note_for_same_root_and_parent_root", func(t *testing.T) {
		f := newSourceMigrationFixture(t)
		claude := filepath.Join(f.context.Home, ".claude", "projects")
		codex := filepath.Join(f.context.Home, ".codex")
		f.write(t, sourceMigrationText("claude", claude, true)+sourceMigrationText("codex", codex, true))
		got := f.migrate(t)
		if !got.Changed || len(got.Converted) != 2 || len(got.OverlapNotes) != 2 ||
			!strings.Contains(got.OverlapNotes[0], "claude") || !strings.Contains(got.OverlapNotes[0], "相同") ||
			!strings.Contains(got.OverlapNotes[1], "codex") || !strings.Contains(got.OverlapNotes[1], "嵌套") {
			t.Fatalf("migration=%+v", got)
		}
		if again := f.migrate(t); again.Changed || len(again.OverlapNotes) != 0 {
			t.Fatalf("repeated notes: %+v", again)
		}
	})
	t.Run("legacy_json_with_dir_migrates_to_new_format_toml", func(t *testing.T) {
		f := newSourceMigrationFixture(t)
		path := filepath.Join(f.root, "settings.json")
		old := filepath.ToSlash(filepath.Join(f.root, "legacy-json"))
		body := fmt.Sprintf(`{"sources":{"claude":{"enabled":true,"dir":%q,"auto_discover":null}}}`, old)
		writeSettingsFixture(t, path, body)
		got := f.migrate(t)
		if !got.Changed || len(got.Converted) != 1 || got.Converted[0].Path != old ||
			!strings.Contains(f.body(t), "[[sources.claude.additional_paths]]") {
			t.Fatalf("legacy JSON not migrated=%+v", got)
		}
		if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("JSON must be archived: %v", err)
		}
		data, err := os.ReadFile(path + ".bak")
		if err != nil || string(data) != body {
			t.Fatalf("backup changed: %q %v", data, err)
		}
	})
	t.Run("additional_path_shape_rejects_empty_relative_root_and_home", func(t *testing.T) {
		f := newSourceMigrationFixture(t)
		root := filepath.VolumeName(f.root) + string(filepath.Separator)
		bad := map[string]string{
			"": "目录不能为空", "  ": "目录不能为空", "logs/claude": "绝对路径", root: "整盘",
			filepath.ToSlash(root): "整盘", "/": "整盘", strings.ToUpper(f.context.Home): "主目录",
		}
		for path, reason := range bad {
			_, err := settings.ValidateAdditionalPathShape(path, f.context.Home)
			if err == nil || !strings.Contains(err.Error(), reason) {
				t.Errorf("invalid path=%q reason=%q got=%v", path, reason, err)
			}
		}
		path := filepath.ToSlash(filepath.Join(f.root, "missing-ok"))
		if got, err := settings.ValidateAdditionalPathShape("  "+path+"  ", f.context.Home); err != nil || got != path {
			t.Fatalf("missing absolute source should be accepted: %q %v", got, err)
		}
	})
	t.Run("additional_path_conflict_rejects_same_and_nested_even_when_disabled_or_missing", func(t *testing.T) {
		f := newSourceMigrationFixture(t)
		parent := filepath.Join(f.root, "parent")
		disabled, missing, active := filepath.Join(parent, "disabled"), filepath.Join(parent, "missing"), filepath.Join(parent, "active")
		existing := []string{disabled, missing, active}
		for _, x := range []struct {
			newPath, existing string
			kind              settings.AdditionalPathRejectKind
		}{
			{filepath.ToSlash(strings.ToUpper(disabled)) + "/", disabled, settings.AdditionalPathAlreadyExists},
			{filepath.Join(missing, "sub"), missing, settings.AdditionalPathNested},
			{parent, disabled, settings.AdditionalPathNested},
		} {
			err := settings.CheckAdditionalPath(existing, x.newPath)
			var e *settings.AdditionalPathReject
			if !errors.As(err, &e) || e.Kind != x.kind || e.Existing != x.existing {
				t.Errorf("new=%q err=%+v want %v for %q", x.newPath, err, x.kind, x.existing)
			}
		}
		if err := settings.CheckAdditionalPath(existing, disabled+"2"); err != nil {
			t.Fatalf("prefix is not a path component: %v", err)
		}
	})
	t.Run("upgrade_old_dir_plus_default_root_fixture_config_expectations", func(t *testing.T) {
		f := newSourceMigrationFixture(t)
		defaultRoot := filepath.Join(f.context.Home, ".claude", "projects")
		custom := filepath.Join(f.root, "custom", "projects")
		for _, path := range []string{defaultRoot, custom} {
			if err := os.MkdirAll(path, 0700); err != nil {
				t.Fatal(err)
			}
		}
		f.write(t, sourceMigrationText("claude", custom, true))
		start := f.load(t).SourceConfig(model.ClaudeCode)
		if !start.LegacyFormat || start.Dir == nil || *start.Dir != custom {
			t.Fatalf("v1 setup=%+v", start)
		}
		got := f.migrate(t)
		if len(got.Converted) != 1 || got.Converted[0].Path != custom {
			t.Fatalf("upgrade=%+v", got)
		}
		assertSourceMigrationNew(t, f.load(t).SourceConfig(model.ClaudeCode), true, settings.AdditionalSourcePath{Path: custom, Enabled: true})
	})
	t.Run("zcode_configuration_migrates_and_roundtrips", func(t *testing.T) {
		f := newSourceMigrationFixture(t)
		f.write(t, "[sources.antigravity_cli]\nenabled = false\n")
		if !f.load(t).SourceConfig(model.MiMo).Enabled || !f.load(t).SourceConfig(model.ZCode).Enabled {
			t.Fatal("missing ZCode key must default to enabled")
		}
		f.write(t, "[sources.antigravity_cli]\nenabled = false\n[sources.deepseek_harness]\nenabled = false\n[sources.zcode]\nenabled = false\n[sources.mimo]\nenabled = false\n[sources.qoder]\nenabled = false\n[sources.qoder_cn]\nenabled = false\n")
		if settings.SettingsFormatRevision != 9 || f.load(t).SourceConfig(model.AntigravityCLI).Enabled {
			t.Fatal("settings format revision or disabled Antigravity lost")
		}
		if err := settings.Update(f.path, func(*settings.Settings) error { return nil }); err != nil {
			t.Fatal(err)
		}
		if f.load(t).SourceConfig(model.AntigravityCLI).Enabled || f.load(t).SourceConfig(model.AgentKind("deepseek-harness")).Enabled ||
			f.load(t).SourceConfig(model.ZCode).Enabled || f.load(t).SourceConfig(model.MiMo).Enabled ||
			f.load(t).SourceConfig(model.Qoder).Enabled || f.load(t).SourceConfig(model.QoderCN).Enabled {
			t.Fatal("disabled Antigravity, ZCode, MiMo, or Qoder did not roundtrip")
		}
	})
	t.Run("codebuddy_default_and_explicit_disable_survive_upgrade", func(t *testing.T) {
		f := newSourceMigrationFixture(t)
		const app = model.CodeBuddyCLI
		f.write(t, "[sources.codex]\nenabled = false\n")
		if cfg := f.load(t).SourceConfig(app); !cfg.Enabled || !cfg.AutoDiscover {
			t.Fatalf("missing CodeBuddy section: %+v", cfg)
		}
		f.write(t, "[sources.codebuddy_cli]\nenabled = false\nauto_discover = true\n[sources.codex]\nenabled = false\n")
		if err := settings.AcceptPrivacyPolicy(f.path); err != nil {
			t.Fatal(err)
		}
		got := f.load(t)
		if got.SourceConfig(app).Enabled || !got.SourceConfig(app).AutoDiscover || got.SourceConfig(model.Codex).Enabled {
			t.Fatalf("paired consent changed source preferences: %s", f.body(t))
		}
	})
	t.Run("qoder_source_keys_default_and_roundtrip", func(t *testing.T) {
		f := newSourceMigrationFixture(t)
		f.write(t, "[sources.codex]\nenabled = false\n")
		if !f.load(t).SourceConfig(model.Qoder).Enabled || !f.load(t).SourceConfig(model.QoderCN).Enabled {
			t.Fatal("missing Qoder keys must default to enabled")
		}
		f.write(t, "[sources.qoder]\nenabled = false\n[sources.qoder_cn]\nenabled = true\n")
		if err := settings.Update(f.path, func(*settings.Settings) error { return nil }); err != nil {
			t.Fatal(err)
		}
		got := f.load(t)
		body := f.body(t)
		if got.SourceConfig(model.Qoder).Enabled || !got.SourceConfig(model.QoderCN).Enabled ||
			!strings.Contains(body, "[sources.qoder]") || !strings.Contains(body, "[sources.qoder_cn]") {
			t.Fatalf("Qoder named settings changed: %s", body)
		}
	})
	t.Run("workbuddy_source_keys_roundtrip", func(t *testing.T) {
		f := newSourceMigrationFixture(t)
		f.write(t, "[sources.workbuddy]\nenabled = false\n[sources.workbuddy_ai]\nenabled = true\n")
		if err := settings.Update(f.path, func(*settings.Settings) error { return nil }); err != nil {
			t.Fatal(err)
		}
		got := f.load(t)
		body := f.body(t)
		if got.SourceConfig(model.WorkBuddy).Enabled || !got.SourceConfig(model.WorkBuddyAI).Enabled ||
			!strings.Contains(body, "[sources.workbuddy]") || !strings.Contains(body, "[sources.workbuddy_ai]") {
			t.Fatalf("WorkBuddy named settings changed: %s", body)
		}
	})
}

func sourceMigrationHasKey(body, key string) bool {
	for line := range strings.SplitSeq(body, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), key+" =") {
			return true
		}
	}
	return false
}
