//go:build windows

package integration_test

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ywltby/tokenscope/internal/core/aggregate"
	"github.com/ywltby/tokenscope/internal/core/model"
	"github.com/ywltby/tokenscope/internal/core/report"
	"github.com/ywltby/tokenscope/internal/core/source/claude"
	"github.com/ywltby/tokenscope/internal/core/source/discovery"
	"github.com/ywltby/tokenscope/internal/testutil"
	"golang.org/x/sys/windows"
)

func TestPortSourceCollectionJunctionLoopsAndDeepBrokenTree(t *testing.T) {
	for _, mode := range []string{"loops", "deep-broken"} {
		t.Run(mode, func(t *testing.T) {
			root := testutil.RecycledTempDir(t)
			base := filepath.Join(root, "src")
			probe := func(link, target, park string) {
				t.Helper()
				cmd := exec.CommandContext(t.Context(), "pwsh", "-NoProfile", "-NonInteractive", "-Command",
					"New-Item -ItemType Junction -Path $env:TOKENSCOPE_TEST_JUNCTION -Target $env:TOKENSCOPE_TEST_JUNCTION_TARGET -ErrorAction Stop | Out-Null")
				cmd.Env = append(os.Environ(), "TOKENSCOPE_TEST_JUNCTION="+link, "TOKENSCOPE_TEST_JUNCTION_TARGET="+target)
				if b, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("create synthetic junction %v %s", err, b)
				}
				t.Cleanup(func() {
					if err := os.Rename(link, filepath.Join(root, park)); err != nil {
						t.Errorf("park synthetic link itself prior to recycling: %v", err)
					}
				})
			}
			amount := "100"
			if mode == "loops" {
				portWrite(t, filepath.Join(base, "A", "request.jsonl"), portClaudeLine("loop", 100, "C:/synthetic/loop"))
				probe(filepath.Join(base, "loop"), base, "parked-outer")
				probe(filepath.Join(base, "A", "self"), filepath.Join(base, "A"), "parked-inner")
			} else {
				amount = "50"
				var mid string
				depth := base
				for i := range 120 {
					depth = filepath.Join(depth, "d")
					if i == 59 {
						mid = depth
					}
				}
				portWrite(t, filepath.Join(depth, "bottom.jsonl"), portClaudeLine("deep", 50, "C:/synthetic/deep"))
				// The Windows Recycle Bin's conservative path-length cutoff is
				// independent of the collector's long-path support. After proving
				// 120 levels, move the ordinary deep half within this fixture.
				t.Cleanup(func() {
					abs, err := filepath.EvalSymlinks(mid)
					if err != nil || abs != mid || !strings.HasPrefix(abs, base+string(filepath.Separator)) {
						t.Errorf("refusing redirected deep synthetic path %s %s %v", mid, abs, err)
						return
					}
					if err := os.Rename(mid, filepath.Join(root, "parked-deep")); err != nil {
						t.Errorf("stage deep fixture for reversible cleanup: %v", err)
					}
				})
				gone, stash := filepath.Join(root, "gone"), filepath.Join(root, "stash")
				if err := os.Mkdir(gone, 0o700); err != nil {
					t.Fatal(err)
				}
				probe(filepath.Join(base, "dangling"), gone, "parked-broken")
				if err := os.Rename(gone, stash); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if err := os.Rename(stash, gone); err != nil {
						t.Errorf("stage synthetic broken link for reversible cleanup: %v", err)
					}
				})
				portWrite(t, filepath.Join(base, "stray.txt"), portClaudeLine("do-not-read", 900, "C:/synthetic/stray"))
			}
			o := portReportOptions(filepath.Join(root, "owned"), []report.SourcePlan{{Agent: model.ClaudeCode, Root: base}})
			r, err := portService(t).Summary(t.Context(), o)
			if err != nil || r.Totals.Requests != 1 || r.Totals.Tokens.Input.String() != amount || len(r.Sources) != 1 || r.Sources[0].Stats.FilesScanned != 1 {
				t.Fatalf("walk lost known event or visited a physical file twice: %+v %v", r, err)
			}
			dangling := slices.ContainsFunc(r.Warnings, func(msg string) bool { return strings.Contains(msg, "失效链接") })
			if dangling != (mode == "deep-broken") || slices.ContainsFunc(r.Warnings, func(msg string) bool { return strings.Contains(msg, "归属冲突") }) {
				t.Fatalf("bad direction/loop diagnostic %v", r.Warnings)
			}
		})
	}
}

func TestPortSourceCollectionFilesAndRootsHaveIndependentDedupe(t *testing.T) {
	for _, mode := range []string{"parents-first", "children-first", "case-alias", "hardlink", "copy"} {
		t.Run(mode, func(t *testing.T) {
			root := testutil.RecycledTempDir(t)
			base := filepath.Join(root, "src")
			first := filepath.Join(base, "a", "top.jsonl")
			original := portClaudeLine("m1", 100, "C:/synthetic/example")
			portWrite(t, first, original)
			plans := []report.SourcePlan{{Agent: model.ClaudeCode, Root: base}}
			nFiles, requests, total := uint64(2), uint64(2), "160"
			switch mode {
			case "hardlink":
				if err := os.Link(first, filepath.Join(base, "a", "hard.jsonl")); err != nil {
					t.Fatal(err)
				}
				requests, total = 1, "100"
			case "copy":
				portWrite(t, filepath.Join(base, "b", "copy.jsonl"), original)
				portWrite(t, filepath.Join(base, "c", "other.jsonl"), portClaudeLine("m2", 70, "C:/synthetic/other"))
				nFiles, total = 3, "170"
			default:
				portWrite(t, filepath.Join(base, "a", "sub", "inner.jsonl"), portClaudeLine("m2", 60, "C:/synthetic/other"))
				leaf := filepath.Join(base, "a")
				if mode == "case-alias" {
					leaf = strings.ToUpper(base) + string(filepath.Separator)
				}
				plans = append(plans, report.SourcePlan{Agent: model.ClaudeCode, Root: leaf})
				if mode == "children-first" {
					slices.Reverse(plans)
				}
			}
			r, err := portService(t).Summary(t.Context(), portReportOptions(filepath.Join(root, "owned"), plans))
			if err != nil || r.Totals.Requests != requests || r.Totals.Tokens.Input.String() != total || len(r.Sources) != 1 || r.Sources[0].Stats.FilesScanned != nFiles {
				t.Fatalf("file arbitration and fact dedupe were conflated: %+v %+v %v", r.Totals, r.Sources, err)
			}
		})
	}
}

func TestPortSourceCollectionContinuesPastSharingConflicts(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	src := filepath.Join(root, "sources")
	for i, p := range []string{"readable/keep-a", "denied-dir/hidden", "mixed/keep-b", "mixed/denied-file"} {
		portWrite(t, filepath.Join(src, filepath.FromSlash(p+".jsonl")), portClaudeLine(fmt.Sprint(i), (i+1)*10, "C:/synthetic/project"))
	}
	denied := filepath.Join(src, "denied-dir")
	file := filepath.Join(src, "mixed", "denied-file.jsonl")
	openExclusive := func(path string, dir bool) windows.Handle {
		t.Helper()
		resolved, err := filepath.EvalSymlinks(path)
		if err != nil || resolved != path || !strings.HasPrefix(resolved, src+string(filepath.Separator)) {
			t.Fatalf("not the synthetic exclusive-sharing witness: %s %s %v", path, resolved, err)
		}
		ptr, err := windows.UTF16PtrFromString(path)
		if err != nil {
			t.Fatal(err)
		}
		flags := uint32(windows.FILE_ATTRIBUTE_NORMAL)
		access := uint32(windows.GENERIC_READ | windows.GENERIC_WRITE)
		if dir {
			flags |= windows.FILE_FLAG_BACKUP_SEMANTICS
			access = windows.GENERIC_READ
		}
		// The test never writes through this handle. Request write access on
		// regular files so backup-style reads also conflict in the Git hook.
		h, err := windows.CreateFile(ptr, access, 0, nil, windows.OPEN_EXISTING, flags, 0)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	dh := openExclusive(denied, true)
	defer windows.CloseHandle(dh)
	fh := openExclusive(file, false)
	defer windows.CloseHandle(fh)
	if _, err := os.ReadDir(denied); !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
		t.Fatalf("synthetic directory is still enumerable: %v", err)
	}
	if _, err := os.ReadFile(file); !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
		t.Fatalf("synthetic file is still readable: %v", err)
	}
	o := portReportOptions(filepath.Join(root, "owned"), []report.SourcePlan{{Agent: model.ClaudeCode, Root: src}})
	r, err := portService(t).Summary(t.Context(), o)
	if err != nil || r.Totals.Requests != 2 || r.Totals.Tokens.Input.String() != "40" || r.Totals.Tokens.Output.String() != "2" || len(r.Sources) != 1 || r.Sources[0].Stats.IOErrors != 1 {
		t.Fatalf("whole round didn't survive partial read conflicts: %+v %v", r, err)
	}
	for _, name := range []string{"denied-dir", "denied-file"} {
		if !slices.ContainsFunc(r.Warnings, func(w string) bool { return strings.Contains(w, name) && strings.Contains(w, "读取") }) {
			t.Fatalf("actionable diagnostic missing for %s in %v", name, r.Warnings)
		}
	}
}

func TestPortSourceCollectionMappingScopeAndTruncation(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	left, right, data := filepath.Join(root, "default"), filepath.Join(root, "env"), filepath.Join(root, "owned")
	mapPath := filepath.Join(root, "claude.json")
	const slug = "C--w-alpha"
	line := func(id, n string) string {
		return fmt.Sprintf(`{"type":"assistant","timestamp":"2026-07-11T14:00:00Z","sessionId":%q,"message":{"id":%q,"model":"claude-sonnet-4-5","usage":{"input_tokens":%s}}}`+"\n", id, id, n)
	}
	leftLog, rightLog := filepath.Join(left, slug, "a.jsonl"), filepath.Join(right, slug, "b.jsonl")
	one, two := line("m1", "100"), line("m2", "60")
	portWrite(t, leftLog, one)
	portWrite(t, rightLog, two+line("m3", "20"))
	portWrite(t, mapPath, `{"projects":{"C:/w/alpha":{}}}`)
	if p, ok := claude.LoadCachedProjectMapping(mapPath).Resolve(slug); !ok || p != "C:/w/alpha" {
		t.Fatalf("missing bound mapping: %s %v", p, ok)
	}
	o := portReportOptions(data, []report.SourcePlan{{Agent: model.ClaudeCode, Root: left, ClaudeMapping: mapPath}, {Agent: model.ClaudeCode, Root: right}})
	o.By = aggregate.ByProject
	s := portService(t)
	check := func(n uint64) {
		t.Helper()
		got, err := s.Summary(t.Context(), o)
		if err != nil || got.Totals.Requests != n || len(got.Groups) != 3 ||
			!slices.ContainsFunc(got.Groups, func(g aggregate.Group) bool { return g.Key == "C:/w/alpha" && g.Requests == 1 }) ||
			!slices.ContainsFunc(got.Groups, func(g aggregate.Group) bool { return g.Key == slug && g.Requests == n-1 }) {
			t.Fatalf("mapping leaked across identically spelled roots or lost facts: %+v %v", got.Groups, err)
		}
	}
	check(3)
	prior := portAGRegistrations(t, data)
	portWrite(t, mapPath, `{"projects":{"C:/w/alpha":{},"C:/w/other":{}}}`)
	portWrite(t, rightLog, two)
	check(3)
	after := portAGRegistrations(t, data)
	if len(prior) != 2 || len(after) != 2 {
		t.Fatalf("expected two persisted registration records: %+v %+v", prior, after)
	}
	if prior[0].Fingerprint != after[0].Fingerprint || prior[0].ContextRevision == after[0].ContextRevision ||
		prior[1].Fingerprint == after[1].Fingerprint || after[0].Observations != prior[0].Observations+1 || after[1].Observations != prior[1].Observations+1 {
		t.Fatalf("mapping and file truncation did not independently invalidate registrations: %+v -> %+v", prior, after)
	}
	o.SourcePlans = []report.SourcePlan{}
	if got, err := s.Summary(t.Context(), o); err != nil || got.Totals.Requests != 3 || len(got.Sources) != 0 {
		t.Fatalf("disabled sources removed prior history or still read: %+v %v", got, err)
	}
}

func TestPortSourceCollectionMigratedDefaultAndEnvironmentUnion(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	home, extra, data := filepath.Join(root, "home"), filepath.Join(root, "external"), filepath.Join(root, "owned")
	defaultRoot := filepath.Join(home, ".claude", "projects")
	portWrite(t, filepath.Join(extra, "proj", "a.jsonl"), portClaudeLine("same", 100, "C:/synthetic/a"))
	portWrite(t, filepath.Join(defaultRoot, "proj", "a-copy.jsonl"), portClaudeLine("same", 100, "C:/synthetic/a"))
	portWrite(t, filepath.Join(defaultRoot, "proj", "b.jsonl"), portClaudeLine("b", 60, "C:/synthetic/b"))
	a, b := report.SourcePlan{Agent: model.ClaudeCode, Root: defaultRoot}, report.SourcePlan{Agent: model.ClaudeCode, Root: extra}
	o := portReportOptions(data, []report.SourcePlan{a, b})
	s := portService(t)
	if r, err := s.Summary(t.Context(), o); err != nil || r.Totals.Requests != 2 || r.Totals.Tokens.Input.String() != "160" || r.Sources[0].Stats.FilesScanned != 3 {
		t.Fatalf("union of legacy plus default %+v %v", r, err)
	}
	portWrite(t, filepath.Join(extra, "proj", "c.jsonl"), portClaudeLine("c", 30, "C:/synthetic/c"))
	disabled := o
	disabled.SourcePlans = []report.SourcePlan{a}
	if r, err := s.Summary(t.Context(), disabled); err != nil || r.Totals.Requests != 2 {
		t.Fatalf("disabling old root read new data or emptied history %+v %v", r, err)
	}
	portWrite(t, filepath.Join(defaultRoot, "proj", "d.jsonl"), portClaudeLine("d", 20, "C:/synthetic/d"))
	if r, err := s.Summary(t.Context(), o); err != nil || r.Totals.Requests != 4 || r.Totals.Tokens.Input.String() != "210" {
		t.Fatalf("re-enabled migrated root %+v %v", r, err)
	}
	ctx := discovery.ContextForHome(home, discovery.StartupEnv{CodexHome: extra, CodexHomeSet: true})
	cxDefault, cxEnv := filepath.Join(home, ".codex", "sessions"), filepath.Join(extra, "sessions")
	for i, p := range []struct{ root, file, id string }{{cxDefault, "a", "x"}, {cxEnv, "a-copy", "x"}, {cxEnv, "b", "y"}} {
		n := 100
		if i == 2 {
			n = 60
		}
		body := fmt.Sprintf(`{"type":"session_meta","timestamp":"2026-07-11T08:00:00Z","payload":{"id":%q,"cwd":"C:/synthetic/codex"}}
{"type":"turn_context","timestamp":"2026-07-11T08:01:00Z","payload":{"model":"gpt-5.6-sol"}}
{"type":"event_msg","timestamp":"2026-07-11T08:02:00Z","payload":{"type":"token_count","info":{"last_token_usage":{"input_tokens":%d,"output_tokens":0,"total_tokens":%d}}}}
`, p.id, n, n)
		portWrite(t, filepath.Join(p.root, "rollout-"+p.file+".jsonl"), body)
	}
	for i, roots := range [][]report.SourcePlan{{{Agent: model.Codex, Root: cxEnv}}, {{Agent: model.Codex, Root: cxDefault}, {Agent: model.Codex, Root: cxEnv}}} {
		opt := portReportOptions(filepath.Join(root, fmt.Sprintf("codex-%d", i)), roots)
		r, err := portService(t).Summary(t.Context(), opt)
		if err != nil || r.Totals.Requests != 2 || r.Totals.Tokens.Input.String() != "160" || r.Sources[0].Stats.FilesScanned != uint64(i+2) {
			t.Fatalf("default/env Codex union %+v %v; context=%+v", r, err, ctx.DefaultRoots[model.Codex])
		}
	}
}
