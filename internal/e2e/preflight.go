package e2e

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/ywltby/tokenscope/internal/core/acceptance"
)

func negativePreflight(ctx context.Context, opt Options, out string, verifyRealData realDataVerifier) error {
	return runNegativePreflight(ctx, opt, out, verifyRealData, func(c *Case) error {
		real, err := acceptance.RealDataDirectory()
		if err != nil {
			return err
		}
		outside := filepath.Join(c.Profile, "external.sock")
		missing := filepath.Join(c.Root, "missing")
		unmade := filepath.Join(c.Out, "not-created")
		beforeR, err := Fingerprint(c.Root)
		if err != nil {
			return err
		}
		beforeP, err := Fingerprint(c.Profile)
		if err != nil {
			return err
		}
		snapshots := map[string][2]string{"before": {beforeR, beforeP}}
		c.Record("synthetic_tree_fingerprints_root_profile", snapshots)
		compareTrees := func(stage string) error {
			r, err := Fingerprint(c.Root)
			if err != nil {
				return err
			}
			p, err := Fingerprint(c.Profile)
			if err != nil {
				return err
			}
			snapshots[stage] = [2]string{r, p}
			if r != beforeR || p != beforeP {
				return fmt.Errorf("%s changed a synthetic tree (root changed: %t, profile changed: %t)", stage, r != beforeR, p != beforeP)
			}
			return nil
		}
		for _, tc := range []struct{ root, endpoint string }{{missing, ""}, {real, ""}, {c.Root, outside}} {
			refused := opt
			refused.Name = "ui-refresh"
			refused.Root, refused.Endpoint, refused.Out = tc.root, tc.endpoint, unmade
			if _, err = Run(c.Ctx, refused); !errors.Is(err, ErrPreflight) {
				return fmt.Errorf("driver unexpectedly accepted invalid native paths: %v", err)
			}
			for _, p := range []string{outside, unmade} {
				if _, err = os.Lstat(p); !errors.Is(err, fs.ErrNotExist) {
					return fmt.Errorf("driver rejection left a path: %s", p)
				}
			}
		}
		c.check("driver_refuses_without_spawn_or_socket", true, "preflight rejects both invalid roots and the outside AF_UNIX endpoint before creating evidence or launching a child")
		if err := compareTrees("after_driver_rejections"); err != nil {
			return err
		}
		for _, tc := range []struct{ stage, root string }{
			{"after_direct_no_root_environment", ""},
			{"after_direct_nonexistent_root", missing},
			{"after_direct_protected_root", real},
		} {
			s, err := c.spawn(tc.root, "")
			if err != nil {
				return err
			}
			wait, cancel := context.WithTimeout(c.Ctx, 8*time.Second)
			var window bool
			ticker := time.NewTicker(2 * time.Millisecond)
			for {
				window = window || hasProcessWindow(s.PID)
				select {
				case <-s.done:
					goto ended
				case <-wait.Done():
					goto ended
				case <-ticker.C:
				}
			}
		ended:
			ticker.Stop()
			err = s.waitExit(wait)
			cancel()
			select {
			case <-s.done:
			default:
				return fmt.Errorf("invalid root direct launch (%s): exit unconfirmed: %w", tc.stage, err)
			}
			if s.ExitCode == nil || *s.ExitCode != 2 || window {
				return fmt.Errorf("invalid root direct launch (%s): code=%v window=%v err=%v", tc.stage, s.ExitCode, window, err)
			}
			if err := compareTrees(tc.stage); err != nil {
				return err
			}
		}
		c.check("entry_refuses_invalid_root_without_application_effects", true, "three direct launches without MYGO_AUTOMATION returned 2, with no windows or tree changes")
		return nil
	})
}

func runNegativePreflight(ctx context.Context, opt Options, out string, verifyRealData realDataVerifier, probe scenarioFunc) error {
	c, err := newCase(ctx, opt, "preflight-negative", filepath.Join(out, "preflight-negative"), "", "", verifyRealData)
	if err != nil {
		return err
	}
	return c.run(probe)
}
