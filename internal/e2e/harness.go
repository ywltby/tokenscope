package e2e

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/ywltby/tokenscope/internal/core/acceptance"
	"github.com/ywltby/tokenscope/internal/core/settings"
)

var ErrPreflight = errors.New("acceptance preflight")
var caseName = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)

type scenarioFunc func(*Case) error

type Options struct {
	Probe                                             string
	Repo, Name, Exe, BuildRecord, Out, Root, Endpoint string
	Timeout                                           time.Duration
}

type Proof struct {
	Scenario    string `json:"scenario"`
	Observation string `json:"observation"`
}
type Check struct {
	Name        string `json:"name"`
	OK          *bool  `json:"ok,omitempty"`
	Observation string `json:"observation,omitempty"`
}

type Case struct {
	Ctx                                                     context.Context
	Name, Root, Profile, LocalAppData, Data, Out, Repo, Exe string
	base, endpoint                                          string
	baseIdentity                                            directoryIdentity
	verifyRealData                                          realDataVerifier
	budget                                                  *sceneBudget
	opt                                                     Options
	sessions                                                []*Session
	details                                                 map[string]any
	proofs                                                  map[string][]Proof
	checks                                                  []Check
	pending                                                 []string
}

func (c *Case) Record(key string, value any) { c.details[key] = value }
func (c *Case) Prove(contract, observation string) {
	if strings.TrimSpace(observation) != "" {
		c.proofs[contract] = append(c.proofs[contract], Proof{c.Name, observation})
	}
}
func (c *Case) check(name string, ok bool, observation string) {
	c.checks = append(c.checks, Check{Name: name, OK: &ok, Observation: observation})
}
func (c *Case) deferCheck(name, observation string) {
	c.pending = append(c.pending, name)
	c.checks = append(c.checks, Check{Name: name, Observation: observation})
}

func newCase(ctx context.Context, opt Options, name, out, externalRoot, endpoint string, verifyRealData realDataVerifier) (*Case, error) {
	if !caseName.MatchString(name) {
		return nil, fmt.Errorf("invalid scenario name %q", name)
	}
	out, err := acceptance.CheckOutputDirectory(out)
	if err != nil {
		return nil, err
	}
	if err = os.MkdirAll(out, 0700); err != nil {
		return nil, err
	}
	parent, err := acceptance.CheckOutputDirectory(fixtureParent(opt.Repo))
	if err != nil {
		return nil, err
	}
	if err = os.MkdirAll(parent, 0700); err != nil {
		return nil, err
	}
	base, err := os.MkdirTemp(parent, "e-")
	if err != nil {
		return nil, err
	}
	identity, err := captureDirectoryIdentity(base)
	if err != nil {
		return nil, fmt.Errorf("capture fixture identity (retained %s): %w", base, err)
	}
	c := &Case{Ctx: ctx, Name: name, Root: filepath.Join(base, "r"), Profile: filepath.Join(base, "p"), Out: out, Repo: opt.Repo, Exe: opt.Exe,
		base: base, baseIdentity: identity, verifyRealData: verifyRealData, endpoint: endpoint, opt: opt, details: map[string]any{}, proofs: map[string][]Proof{}}
	if externalRoot != "" {
		c.Root = externalRoot
	}
	c.LocalAppData = filepath.Join(c.Profile, "AppData", "Local")
	c.Data = filepath.Join(c.Root, "tokenscope")
	for _, p := range []string{c.Root, c.LocalAppData, filepath.Join(c.Profile, "AppData", "Roaming")} {
		if err := os.MkdirAll(p, 0700); err != nil {
			return nil, fmt.Errorf("%s (retained fixture %s): %w", p, base, err)
		}
	}
	return c, nil
}

func (c *Case) Subcase(name string, fn func(*Case) error) error {
	if !caseName.MatchString(name) {
		return fmt.Errorf("invalid subcase name %q", name)
	}
	ctx := c.Ctx
	if c.budget != nil {
		c.budget.pause()
		defer c.budget.resume()
		ctx = c.budget.parent
	}
	if err := context.Cause(c.Ctx); err != nil {
		return err
	}
	sub, err := newCase(ctx, c.opt, c.Name+"-"+name, filepath.Join(c.Out, name), "", "", c.verifyRealData)
	if err != nil {
		return err
	}
	err = sub.run(fn)
	for id, observations := range sub.proofs {
		c.proofs[id] = append(c.proofs[id], observations...)
	}
	return err
}

func (c *Case) run(fn scenarioFunc) (err error) {
	outer := c.Ctx
	budget := startSceneBudget(outer, c.opt.Timeout)
	c.Ctx, c.budget = budget.ctx, budget
	defer func() {
		budget.pause()
		budget.cancel(nil)
		c.Ctx, c.budget = outer, nil
	}()
	started := time.Now()
	if err = context.Cause(c.Ctx); err == nil {
		err = fn(c)
	}
	if err != nil {
		for i, s := range c.sessions {
			select {
			case <-s.done:
				continue
			default:
			}
			if s.Window == 0 {
				continue
			}
			if nodes, e := s.Tree(); e == nil {
				c.Record(fmt.Sprintf("failure_tree_%d", i+1), nodes)
			}
			if e := s.Capture(fmt.Sprintf("failure-window-%d.png", i+1)); e != nil {
				c.Record(fmt.Sprintf("failure_capture_error_%d", i+1), e.Error())
			}
		}
	}
	allStopped := true
	for _, s := range c.sessions {
		err = errors.Join(err, s.stop())
		select {
		case <-s.done:
		default:
			allStopped = false
		}
	}
	budget.pause()
	err = errors.Join(err, context.Cause(c.Ctx))
	if c.verifyRealData != nil {
		if !allStopped {
			c.check("real_data_untouched", false, "process exit unconfirmed, protected directory verification unavailable")
		} else {
			_, diff, fingerprintErr := c.verifyRealData(outer, "case:"+c.Name)
			if diff != nil {
				c.Record("real_data_difference", diff)
			}
			c.check("real_data_untouched", fingerprintErr == nil, "SHA-256 tree fingerprint of the OS user's TokenScope directory after stopping scenario processes")
			err = errors.Join(err, fingerprintErr)
		}
	}
	failed := []string{}
	for _, check := range c.checks {
		if check.OK != nil && !*check.OK {
			failed = append(failed, check.Name)
		}
	}
	if len(failed) != 0 {
		err = errors.Join(err, fmt.Errorf("failed acceptance checks: %s", strings.Join(failed, ", ")))
	}
	err = errors.Join(err, context.Cause(outer))
	status := "passed"
	failure := ""
	if err != nil {
		status = "failed"
		failure = err.Error()
	} else if len(c.pending) > 0 {
		status = "partially-verified"
	}
	var retained string
	if err != nil || len(c.pending) > 0 {
		retained = c.base
	}
	// Persist the scenario facts before attempting disposal. Cleanup has its
	// own exclusive receipt so evidence is never overwritten or followed.
	writeErr := writeEvidence(c.Out, map[string]any{
		"scenario": c.Name, "status": status, "error": failure, "elapsed_ms": time.Since(started).Milliseconds(),
		"status_scope": "scenario checks before fixture cleanup; final outcome also requires cleanup.json and the suite result",
		"checks":       append([]Check{}, c.checks...), "failed": failed, "pending": append([]string{}, c.pending...),
		"contracts": c.proofs, "details": c.details,
		"launches": c.launchEvidence(), "fixture": c.base, "fixture_identity": c.baseIdentity,
		"retained_fixture": retained, "cleanup_record": "cleanup.json",
	})
	if writeErr != nil {
		return errors.Join(err, fmt.Errorf("write evidence (retained fixture %s): %w", c.base, writeErr))
	}
	cleanup, cleanupErr := os.OpenFile(filepath.Join(c.Out, "cleanup.json"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if cleanupErr != nil {
		return errors.Join(err, fmt.Errorf("reserve cleanup record (retained fixture %s): %w", c.base, cleanupErr))
	}
	cleanupRecord := func(status, failure string) map[string]any {
		return map[string]any{"status": status, "error": failure, "fixture": c.base,
			"identity": c.baseIdentity, "recorded_at": time.Now().UTC()}
	}
	if cleanupErr = updateEvidenceHandle(cleanup, cleanupRecord("prepared", "")); cleanupErr != nil {
		return errors.Join(err, fmt.Errorf("prepare cleanup record (retained fixture %s): %w", c.base, cleanupErr), cleanup.Close())
	}
	// A cancellation while evidence was being synchronized must retain the
	// fixture instead of starting a background disposal after the deadline.
	err = errors.Join(err, context.Cause(outer))
	cleanupStatus, cleanupError := "retained", ""
	if err == nil && len(c.pending) == 0 {
		if cleanupErr := recycleCase(outer, c.Repo, c.base, c.baseIdentity); cleanupErr != nil {
			err = errors.Join(err, cleanupErr)
			if cleanupErr != context.Canceled && cleanupErr != context.DeadlineExceeded {
				cleanupStatus = "unconfirmed"
			}
			cleanupError = cleanupErr.Error()
		} else {
			cleanupStatus = "recycled"
		}
	}
	if err != nil && cleanupError == "" {
		cleanupError = err.Error()
	}
	cleanupErr = errors.Join(updateEvidenceHandle(cleanup, cleanupRecord(cleanupStatus, cleanupError)), cleanup.Close())
	if cleanupErr != nil {
		cleanupErr = fmt.Errorf("write cleanup record after status %s for fixture %s: %w", cleanupStatus, c.base, cleanupErr)
	}
	return errors.Join(err, cleanupErr)
}

func Scenarios() []string {
	all := scenarios()
	names := make([]string, 0, len(all))
	for k := range all {
		names = append(names, k)
	}
	slices.Sort(names)
	return names
}

func selectScenarios(name string, registered []string) ([]string, error) {
	if name != "all" {
		if !slices.Contains(registered, name) {
			return nil, fmt.Errorf("unknown scenario %q", name)
		}
		return []string{name}, nil
	}

	// Check for omissions by name. New scenarios join the suite automatically.
	required := []string{
		"privacy-accept-order", "privacy-denied-business", "privacy-preseeded",
		"privacy-variants-close", "privacy-variants-corrupt",
		"ui-antigravity-ide", "ui-cache-tiers", "ui-ccs-import", "ui-collection-status",
		"ui-identity", "ui-pricing", "ui-refresh", "ui-single-instance", "ui-source-paths", "ui-system",
	}
	for revision := 2; revision < int(settings.PrivacyPolicyRevision); revision++ {
		required = append(required, fmt.Sprintf("privacy-revision%d-consent", revision))
	}
	for _, scene := range required {
		if !slices.Contains(registered, scene) {
			return nil, fmt.Errorf("missing required native scenario %q", scene)
		}
	}
	// The desktop pixel matrix needs a separate interactive session.
	return slices.DeleteFunc(slices.Clone(registered), func(scene string) bool { return scene == desktopVisualScenario }), nil
}

func scenarios() map[string]scenarioFunc {
	all := map[string]scenarioFunc{"ui-single-instance": singleInstance, desktopVisualScenario: uiVisual}
	for _, group := range []map[string]scenarioFunc{privacyScenarios(), uiScenarios(), businessScenarios()} {
		for n, fn := range group {
			if _, dup := all[n]; dup {
				panic("duplicate native scenario: " + n)
			}
			all[n] = fn
		}
	}
	return all
}

type Result struct {
	Probe          string                 `json:"contract_probe,omitempty"`
	Status         string                 `json:"status"`
	Scenarios      map[string]string      `json:"scenarios"`
	Proofs         map[string][]Proof     `json:"contracts"`
	Missing        []string               `json:"missing_contracts"`
	RealBefore     string                 `json:"real_data_before"`
	RealAfter      string                 `json:"real_data_after"`
	RealUnchanged  bool                   `json:"real_data_untouched"`
	RealDifference *fingerprintDifference `json:"real_data_difference,omitempty"`
	Build          BuildRecord            `json:"build"`
}

// Run is the only suite entry. User-supplied isolated paths are rejected
// before any evidence directory, fixture, Unix socket or subprocess exists.
func Run(ctx context.Context, opt Options) (result Result, err error) {
	if opt.Name == "" {
		opt.Name = "all"
	}
	if opt.Root != "" || opt.Endpoint != "" {
		cfg, e := acceptance.ValidateAcceptanceEnv(opt.Root, opt.Endpoint, acceptance.BeforeSpawn)
		if e != nil {
			return result, fmt.Errorf("%w: %v", ErrPreflight, e)
		}
		if files, e := os.ReadDir(cfg.Root); e != nil || len(files) != 0 {
			return result, fmt.Errorf("%w: explicitly supplied root must be empty", ErrPreflight)
		}
		opt.Root, opt.Endpoint = cfg.Root, cfg.Endpoint
		if opt.Name == "all" {
			return result, fmt.Errorf("%w: supplied isolated paths select one scenario", ErrPreflight)
		}
	}
	if opt.Timeout <= 0 {
		opt.Timeout = 3 * time.Minute
	}
	selection, err := selectScenarios(opt.Name, Scenarios())
	if err != nil {
		return result, err
	}
	if opt.Probe != "" {
		if opt.Name == "all" || !slices.ContainsFunc(contractCases(opt.Name), func(v contractCase) bool { return v.name == opt.Probe }) {
			return result, fmt.Errorf("unknown contract probe %q for %q", opt.Probe, opt.Name)
		}
	}
	for which, value := range map[string]*string{"repo": &opt.Repo, "evidence": &opt.Out, "binary": &opt.Exe, "record": &opt.BuildRecord} {
		abs, e := filepath.Abs(*value)
		if e != nil {
			return result, fmt.Errorf("%s: %w", which, e)
		}
		*value = abs
	}
	build, e := verifyBuild(ctx, opt)
	if e != nil {
		return result, fmt.Errorf("%w: %v", ErrPreflight, e)
	}
	out, e := acceptance.CheckOutputDirectory(opt.Out)
	if e != nil {
		return result, fmt.Errorf("%w: %v", ErrPreflight, e)
	}
	opt.Out = out
	real, e := acceptance.RealDataDirectory()
	if e != nil {
		return result, e
	}
	guard, e := newRealDataGuard(ctx, real)
	if e != nil {
		return result, fmt.Errorf("baseline real data fingerprint: %w", e)
	}
	verifyRealData := guard.check
	names, e := contractIDs(opt.Repo)
	if e != nil {
		return result, e
	}
	if e = os.MkdirAll(out, 0700); e != nil {
		return result, e
	}
	result = Result{Probe: opt.Probe, Scenarios: map[string]string{}, Proofs: map[string][]Proof{}, RealBefore: guard.before, Build: build}
	defer func() {
		after, diff, guardErr := verifyRealData(ctx, "suite-final")
		result.RealAfter, result.RealUnchanged, result.RealDifference = after, !guard.incomplete, diff
		err = errors.Join(err, guardErr, context.Cause(ctx))
		result.Status = "passed"
		for _, state := range result.Scenarios {
			if state == "partially-verified" {
				result.Status = state
				break
			}
		}
		if err != nil {
			result.Status = "failed"
		}
		err = errors.Join(err, writeEvidence(out, result))
	}()
	all := scenarios()
	for _, name := range selection {
		if ctx.Err() != nil {
			return result, errors.Join(err, ctx.Err())
		}
		fmt.Printf("native acceptance: %s\n", name)
		c, e := newCase(ctx, opt, name, filepath.Join(out, name), opt.Root, opt.Endpoint, verifyRealData)
		if e == nil {
			fn := all[name]
			names := contractCases(name)
			if opt.Probe != "" {
				for _, p := range names {
					if p.name == opt.Probe {
						fn = p.fn
					}
				}
			} else if opt.Name == "all" && len(names) > 0 {
				original := fn
				fn = func(c *Case) error {
					if err := original(c); err != nil {
						return err
					}
					return runContractProbes(c)
				}
			}
			e = c.run(fn)
			for id, proof := range c.proofs {
				result.Proofs[id] = append(result.Proofs[id], proof...)
			}
		}
		if e != nil {
			result.Scenarios[name] = "failed"
			err = errors.Join(err, fmt.Errorf("%s: %w", name, e))
		} else if len(c.pending) > 0 {
			result.Scenarios[name] = "partially-verified"
		} else {
			result.Scenarios[name] = "passed"
		}
		if name == "ui-single-instance" && e == nil {
			if e = judgeSingleInstance(ctx, opt, c.Out); e != nil {
				result.Scenarios[name] = "failed"
				err = errors.Join(err, e)
			}
		}
	}
	if opt.Name == "all" {
		for _, name := range names {
			if len(result.Proofs[name]) == 0 {
				result.Missing = append(result.Missing, name)
			}
		}
		if len(result.Missing) != 0 {
			err = errors.Join(err, fmt.Errorf("missing native contract evidence: %s", strings.Join(result.Missing, ", ")))
		}
		if e = negativePreflight(ctx, opt, out, verifyRealData); e != nil {
			err = errors.Join(err, e)
		}
	}
	for id := range result.Proofs {
		if !slices.Contains(names, id) {
			err = errors.Join(err, fmt.Errorf("unknown native interaction contract: %s", id))
		}
	}
	return result, err
}

func contractIDs(repo string) ([]string, error) {
	b, err := os.ReadFile(filepath.Join(repo, "internal", "ui", "views", "interaction-contracts.tsv"))
	if err != nil {
		return nil, err
	}
	var out []string
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		id, _, ok := strings.Cut(line, "\t")
		if !ok || id == "" || slices.Contains(out, id) {
			return nil, fmt.Errorf("invalid contract-ledger line %q", line)
		}
		out = append(out, id)
	}
	if len(out) != 39 {
		return nil, fmt.Errorf("want 39 interaction contracts, got %d", len(out))
	}
	return out, nil
}
