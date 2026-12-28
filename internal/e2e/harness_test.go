package e2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ywltby/tokenscope/internal/testutil"
)

func TestAllScenariosReachBuildPreflight(t *testing.T) {
	// Stop at the build check, before accessing any user directories.
	root := testutil.RecycledTempDir(t)
	_, err := Run(t.Context(), Options{
		Name: "all", Repo: root, Out: filepath.Join(root, "out"),
		BuildRecord: filepath.Join(root, "missing.json"), Exe: filepath.Join(root, "missing.exe"),
	})
	if !errors.Is(err, ErrPreflight) {
		t.Fatalf("registered scenarios must reach build preflight: %v", err)
	}
}

func TestSelectScenarios(t *testing.T) {
	registered := Scenarios()
	got, err := selectScenarios("all", registered)
	if err != nil || !slices.Contains(registered, desktopVisualScenario) || slices.Contains(got, desktopVisualScenario) || len(got) != len(registered)-1 {
		t.Fatalf("all must run every non-desktop scenario: %v, %v", got, err)
	}
	for _, name := range registered {
		single, err := selectScenarios(name, registered)
		if err != nil || !slices.Equal(single, []string{name}) {
			t.Fatalf("single %s: %v, %v", name, single, err)
		}
		if name == desktopVisualScenario {
			continue
		}
		if !slices.Contains(got, name) {
			t.Errorf("missing registered scenario %q", name)
		}
	}
	if _, err := selectScenarios("unknown", registered); err == nil {
		t.Fatal("accepted an unknown scenario")
	}
	extended := append(slices.Clone(registered), "ui-future")
	if all, err := selectScenarios("all", extended); err != nil || !slices.Contains(all, "ui-future") {
		t.Fatalf("new scenario excluded: %v, %v", all, err)
	}
	for _, name := range []string{"privacy-revision13-consent", "privacy-revision12-consent", "privacy-revision11-consent", "privacy-revision10-consent", "ui-antigravity-ide", "ui-single-instance"} {
		changed := slices.Clone(registered)
		i := slices.Index(changed, name)
		if i < 0 {
			t.Fatalf("expected %q in registry", name)
		}
		changed[i] = "ui-replacement"
		if _, err := selectScenarios("all", changed); err == nil {
			t.Fatalf("same-size registry silently dropped %q", name)
		}
	}
}

func TestCaseActiveBudgetExcludesSubcaseAndFingerprintTime(t *testing.T) {
	for _, expire := range []bool{false, true} {
		t.Run(fmt.Sprintf("expire=%t", expire), func(t *testing.T) {
			root := testutil.RecycledTempDir(t)
			repo := testutil.CheckoutRoot(t)
			synctest.Test(t, func(t *testing.T) {
				outer := t.Context()
				var boundaries []string
				check := func(ctx context.Context, boundary string) (string, *fingerprintDifference, error) {
					if ctx != outer {
						t.Error("guard does not use the outer cancellation context")
					}
					boundaries = append(boundaries, boundary)
					time.Sleep(2 * time.Second)
					return "", nil, ctx.Err()
				}
				c, err := newCase(outer, Options{Repo: repo, Timeout: time.Second}, "budget", filepath.Join(root, "out"), "", "", check)
				if err != nil {
					t.Fatal(err)
				}
				var children []*Case
				err = c.run(func(c *Case) error {
					c.deferCheck("synthetic", "retain until after assertions")
					time.Sleep(600 * time.Millisecond)
					for _, name := range []string{"first", "second"} {
						if err := c.Subcase(name, func(child *Case) error {
							children = append(children, child)
							child.deferCheck("synthetic", "retain until after assertions")
							time.Sleep(900 * time.Millisecond)
							return context.Cause(child.Ctx)
						}); err != nil {
							return err
						}
					}
					if expire {
						time.Sleep(450 * time.Millisecond)
					} else {
						time.Sleep(300 * time.Millisecond)
					}
					return nil // The harness, not the scenario, must enforce the timeout.
				})
				if expire && !errors.Is(err, context.DeadlineExceeded) || !expire && err != nil {
					t.Fatalf("scene active budget result: %v (expire=%t)", err, expire)
				}
				if want := []string{"case:budget-first", "case:budget-second", "case:budget"}; !slices.Equal(boundaries, want) {
					t.Fatalf("guard boundaries = %v, want %v", boundaries, want)
				}
				for _, fixture := range append(children, c) {
					if err := recycleCase(t.Context(), repo, fixture.base, fixture.baseIdentity); err != nil {
						t.Fatal(err)
					}
				}
			})
		})
	}
}

func TestCaseFingerprintAfterSessionStopBeforeEvidence(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	ctx := t.Context()
	c, err := newCase(ctx, Options{Repo: testutil.CheckoutRoot(t), Timeout: 5 * time.Second},
		"ordered", filepath.Join(root, "out"), "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("python", "-B", "-c", "import sys; sys.stdin.buffer.read()")
	noLaunchConsole(cmd)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	s := &Session{Case: c, cmd: cmd, done: make(chan struct{})}
	go func() {
		_ = cmd.Wait()
		close(s.done)
	}()
	c.sessions = append(c.sessions, s)
	guardRan := false
	c.verifyRealData = func(guardCtx context.Context, _ string) (string, *fingerprintDifference, error) {
		guardRan = true
		select {
		case <-s.done:
		default:
			return "", nil, errors.New("guard ran before the process stopped")
		}
		for _, name := range []string{"evidence.json", "cleanup.json"} {
			if _, err := os.Stat(filepath.Join(c.Out, name)); !errors.Is(err, os.ErrNotExist) {
				return "", nil, fmt.Errorf("%s already exists before guard: %v", name, err)
			}
		}
		if _, err := os.Stat(c.base); err != nil {
			return "", nil, fmt.Errorf("fixture missing before guard: %w", err)
		}
		if guardCtx != ctx || guardCtx == c.Ctx {
			return "", nil, errors.New("guard shared the scene execution context")
		}
		return "", nil, nil
	}
	if err := c.run(func(*Case) error { return nil }); err != nil || !guardRan {
		t.Fatalf("process/guard/evidence ordering: guard=%t, %v", guardRan, err)
	}
	if _, err := os.Stat(c.base); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("fixture was not recycled after a successful decision: %v", err)
	}
}

func TestNegativePreflightRetainsFixtureOnGuardFailure(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	ctx := t.Context()
	change := errors.New("synthetic preflight guard failure")
	var c *Case
	check := func(guardCtx context.Context, boundary string) (string, *fingerprintDifference, error) {
		if c == nil || boundary != "case:preflight-negative" || guardCtx != ctx || c.Ctx == guardCtx {
			return "", nil, errors.New("preflight guard did not run outside the probe budget")
		}
		return "", nil, change
	}
	err := runNegativePreflight(ctx, Options{Repo: testutil.CheckoutRoot(t), Timeout: time.Second}, root, check, func(caseUnderTest *Case) error {
		c = caseUnderTest
		return nil // Synthetic clean probe, without launching an acceptance build.
	})
	if !errors.Is(err, change) {
		t.Fatalf("preflight did not fail on the synthetic guard: %v", err)
	}
	assertCaseRetained(t, c)
}

func TestOuterCancellationDuringFingerprintRetainsFixture(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	check := func(guardCtx context.Context, _ string) (string, *fingerprintDifference, error) {
		cancel()
		if !errors.Is(guardCtx.Err(), context.Canceled) {
			t.Error("guard did not observe outer cancellation")
		}
		return "", nil, nil // The harness must still fail closed.
	}
	c, err := newCase(ctx, Options{Repo: testutil.CheckoutRoot(t), Timeout: time.Second}, "cancel",
		filepath.Join(root, "out"), "", "", check)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.run(func(*Case) error { return nil }); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation was not retained: %v", err)
	}
	assertCaseRetained(t, c)
}

func TestEmptyEvidenceCollectionsEncodeAsJSONArrays(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	c, err := newCase(t.Context(), Options{Repo: testutil.CheckoutRoot(t)}, "empty",
		filepath.Join(root, "out"), "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.run(func(*Case) error { return nil }); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(c.Out, "evidence.json"))
	if err != nil {
		t.Fatal(err)
	}
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"checks", "failed", "pending"} {
		if string(payload[field]) != "[]" {
			t.Errorf("%s = %s, want an empty JSON array", field, payload[field])
		}
	}
}

func TestCanceledDisposalDoesNotStartRecyclingFixture(t *testing.T) {
	root := testutil.RecycledTempDir(t)
	c, err := newCase(t.Context(), Options{Repo: testutil.CheckoutRoot(t)}, "recycle-canceled",
		filepath.Join(root, "out"), "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err = recycleCase(ctx, c.Repo, c.base, c.baseIdentity)
	_, statErr := os.Stat(c.base)
	if !errors.Is(err, context.Canceled) || statErr != nil {
		t.Fatalf("canceled recycler ran or did not report cancellation: %v, fixture: %v", err, statErr)
	}
	if err := recycleCase(t.Context(), c.Repo, c.base, c.baseIdentity); err != nil {
		t.Fatal(err)
	}
}

func assertCaseRetained(t *testing.T, c *Case) {
	t.Helper()
	if _, err := os.Stat(c.base); err != nil {
		t.Fatalf("fixture not retained in place: %v", err)
	}
	f, err := os.Open(filepath.Join(c.Out, "cleanup.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cleanup struct {
		Status string
	}
	if err := errors.Join(json.NewDecoder(f).Decode(&cleanup), f.Close()); err != nil {
		t.Fatal(err)
	}
	if cleanup.Status != "retained" {
		t.Fatalf("cleanup = %+v", cleanup)
	}
	if err := recycleCase(t.Context(), c.Repo, c.base, c.baseIdentity); err != nil {
		t.Fatal(err)
	}
}

func TestFingerprintChangeRetainsScenarioAndSubcaseFixtures(t *testing.T) {
	for _, nested := range []bool{false, true} {
		name := "scenario"
		if nested {
			name = "subcase"
		}
		t.Run(name, func(t *testing.T) {
			tmp := testutil.RecycledTempDir(t)
			protected := filepath.Join(tmp, "synthetic-protected")
			if err := os.Mkdir(protected, 0700); err != nil {
				t.Fatal(err)
			}
			before, err := Fingerprint(protected)
			if err != nil {
				t.Fatal(err)
			}
			change := errors.New("synthetic protected fingerprint changed")
			check := func(context.Context, string) (string, *fingerprintDifference, error) {
				after, err := Fingerprint(protected)
				if err != nil {
					return "", nil, err
				}
				if after != before {
					return after, nil, change
				}
				return after, nil, nil
			}
			c, err := newCase(t.Context(), Options{Repo: testutil.CheckoutRoot(t)}, "synthetic", filepath.Join(tmp, "out"), "", "", check)
			if err != nil {
				t.Fatal(err)
			}
			var affected *Case
			mutate := func(current *Case) error {
				affected = current
				return os.WriteFile(filepath.Join(protected, "changed"), []byte("synthetic"), 0600)
			}
			err = c.run(func(current *Case) error {
				if nested {
					return current.Subcase("nested", mutate)
				}
				return mutate(current)
			})
			if !errors.Is(err, change) {
				t.Errorf("fingerprint change did not fail scenario: %v", err)
			}
			if affected == nil {
				t.Fatal("synthetic scenario did not run")
			}
			if _, err := os.Stat(affected.base); err != nil {
				t.Fatalf("fixture not retained in place: %v", err)
			}
			var evidence struct {
				Status   string   `json:"status"`
				Retained string   `json:"retained_fixture"`
				Failed   []string `json:"failed"`
			}
			data, err := os.ReadFile(filepath.Join(affected.Out, "evidence.json"))
			if err != nil {
				t.Fatal(err)
			}
			if err = json.Unmarshal(data, &evidence); err != nil {
				t.Fatal(err)
			}
			if evidence.Status != "failed" || evidence.Retained != affected.base || !slices.Contains(evidence.Failed, "real_data_untouched") {
				t.Fatalf("incorrect scenario evidence: %+v", evidence)
			}
			var cleanup struct {
				Status string `json:"status"`
				Error  string `json:"error"`
			}
			data, err = os.ReadFile(filepath.Join(affected.Out, "cleanup.json"))
			if err != nil {
				t.Fatal(err)
			}
			if err = json.Unmarshal(data, &cleanup); err != nil {
				t.Fatal(err)
			}
			if cleanup.Status != "retained" || cleanup.Error == "" {
				t.Fatalf("incorrect cleanup receipt: %+v", cleanup)
			}
			if err := recycleCase(t.Context(), c.Repo, affected.base, affected.baseIdentity); err != nil {
				t.Fatal(err)
			}
			if nested {
				if err := recycleCase(t.Context(), c.Repo, c.base, c.baseIdentity); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestCaseRetainsIncompleteFailedAndUnwrittenEvidence(t *testing.T) {
	for _, kind := range []string{"pending", "false-check", "error", "cancel", "evidence-exists"} {
		t.Run(kind, func(t *testing.T) {
			root := testutil.RecycledTempDir(t)
			out := filepath.Join(root, "out")
			if err := os.Mkdir(out, 0700); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			c := &Case{Ctx: ctx, Name: "synthetic", base: filepath.Join(root, "must-retain"), Out: out,
				details: map[string]any{}, proofs: map[string][]Proof{}}
			if err := os.Mkdir(c.base, 0700); err != nil {
				t.Fatal(err)
			}
			if kind == "evidence-exists" {
				if err := os.WriteFile(filepath.Join(out, "evidence.json"), []byte("untouched"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			err := c.run(func(c *Case) error {
				switch kind {
				case "pending":
					c.deferCheck("not-observed", "synthetic pending")
				case "false-check":
					c.check("observed-failure", false, "synthetic failed check")
				case "error":
					return errors.New("synthetic scenario error")
				case "cancel":
					cancel()
				}
				return nil
			})
			if kind == "pending" && err != nil {
				t.Fatalf("pending is not a failure: %v", err)
			}
			if kind != "pending" && err == nil {
				t.Fatal("failure was reported as success")
			}
			if info, e := os.Stat(c.base); e != nil || !info.IsDir() {
				t.Fatalf("fixture not retained: %v", e)
			}
			data, e := os.ReadFile(filepath.Join(out, "evidence.json"))
			if e != nil {
				t.Fatal(e)
			}
			if kind == "evidence-exists" {
				if string(data) != "untouched" {
					t.Fatal("existing evidence was overwritten")
				}
				return
			}
			var evidence struct {
				Status   string `json:"status"`
				Retained string `json:"retained_fixture"`
			}
			if e := json.Unmarshal(data, &evidence); e != nil {
				t.Fatal(e)
			}
			want := "failed"
			if kind == "pending" {
				want = "partially-verified"
			}
			if evidence.Status != want || evidence.Retained != c.base {
				t.Fatalf("misleading evidence: %+v", evidence)
			}
		})
	}
}

func TestCaseWritesEvidenceBeforeRecyclingCreationIdentity(t *testing.T) {
	for _, mode := range []string{"success", "wrong-identity", "evidence-error", "cleanup-exists"} {
		t.Run(mode, func(t *testing.T) {
			fixture := testutil.RecycledTempDir(t)
			c, err := newCase(t.Context(), Options{Repo: testutil.CheckoutRoot(t)}, "synthetic",
				filepath.Join(fixture, "out"), "", "", nil)
			if err != nil {
				t.Fatal(err)
			}
			original := c.baseIdentity
			if mode == "wrong-identity" {
				c.baseIdentity[1] = "0"
			}
			if mode == "cleanup-exists" {
				if e := os.WriteFile(filepath.Join(c.Out, "cleanup.json"), []byte("untouched"), 0600); e != nil {
					t.Fatal(e)
				}
			}
			err = c.run(func(c *Case) error {
				if mode == "evidence-error" {
					c.Record("cannot-marshal", make(chan int))
				}
				return nil
			})
			if mode == "success" {
				if err != nil {
					t.Fatal(err)
				}
				if _, e := os.Stat(c.base); !errors.Is(e, os.ErrNotExist) {
					t.Fatalf("successful fixture still present: %v", e)
				}
			} else {
				if err == nil {
					t.Fatal("unsafe cleanup or evidence error was ignored")
				}
				if _, e := os.Stat(c.base); e != nil {
					t.Fatalf("failed fixture was recycled: %v", e)
				}
				// The behavior under test has completed; dispose this synthetic
				// test's retained root with its original identity.
				if e := recycleCase(t.Context(), c.Repo, c.base, original); e != nil {
					t.Fatal(e)
				}
			}
			if mode == "cleanup-exists" {
				b, e := os.ReadFile(filepath.Join(c.Out, "cleanup.json"))
				if e != nil || string(b) != "untouched" {
					t.Fatalf("old cleanup record changed: %q %v", b, e)
				}
			} else if mode != "evidence-error" {
				b, e := os.ReadFile(filepath.Join(c.Out, "cleanup.json"))
				if e != nil {
					t.Fatal(e)
				}
				var cleanup struct {
					Status string `json:"status"`
				}
				if e := json.Unmarshal(b, &cleanup); e != nil {
					t.Fatal(e)
				}
				want := "recycled"
				if mode != "success" {
					want = "unconfirmed"
				}
				if cleanup.Status != want {
					t.Fatalf("cleanup = %+v", cleanup)
				}
			}
		})
	}
}

func TestDriverDeniesInvalidRootAndOutsideEndpointBeforePreparingEvidence(t *testing.T) {
	dir := testutil.RecycledTempDir(t)
	valid := filepath.Join(dir, "root")
	if err := os.Mkdir(valid, 0700); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(dir, "outside.sock")
	evidence := filepath.Join(dir, "not-created")
	for _, tc := range []struct{ root, endpoint string }{
		{filepath.Join(dir, "absent"), ""},
		{valid, outside},
	} {
		_, err := Run(t.Context(), Options{Repo: testutil.CheckoutRoot(t), Name: "ui-refresh", Root: tc.root, Endpoint: tc.endpoint, Out: evidence})
		if !errors.Is(err, ErrPreflight) {
			t.Fatalf("want first-stage preflight rejection for %q: %v", tc.root, err)
		}
	}
	for _, p := range []string{evidence, outside} {
		if _, err := os.Lstat(p); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("preflight created %q: %v", p, err)
		}
	}
}
