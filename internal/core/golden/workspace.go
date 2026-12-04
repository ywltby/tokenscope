package golden

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/ywltby/tokenscope/internal/core/acceptance"
	"github.com/ywltby/tokenscope/internal/core/fsutil"
)

type fixtureJunction struct {
	Link   string `json:"link"`
	Target string `json:"target"`
}

// MaterializeFixtureJunctions is only for ordinary-mode differential fixtures.
// It starts from the unchanged strict acceptance proof of an entirely plain
// workspace; it never admits a preexisting reparse point or hard link.
// Its optional manifest declares portable paths, not arbitrary OS targets.
func MaterializeFixtureJunctions(ctx context.Context, root string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if filepath.Clean(root) != root {
		return false, errors.New("golden junction root must be a canonical path")
	}
	conf, err := acceptance.ValidateAcceptanceEnv(root, "", acceptance.BeforeSpawn)
	if err != nil {
		return false, err
	}
	fsRoot, err := os.OpenRoot(conf.Root)
	if err != nil {
		return false, err
	}
	defer fsRoot.Close()
	raw, err := fsRoot.ReadFile("junctions.json")
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !jsontext.Value(raw).IsValid() {
		return false, errors.New("invalid or ambiguous junctions.json")
	}
	var plan []fixtureJunction
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&plan); err != nil {
		return false, fmt.Errorf("decode junctions.json: %w", err)
	}
	if plan == nil {
		return false, errors.New("junctions.json must be an array")
	}
	if len(plan) == 0 {
		return false, nil
	}
	if err := validateFixtureJunctionPlan(conf.Root, plan); err != nil {
		return false, err
	}
	for _, item := range plan {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if err := writeFixtureJunction(item.Link, item.Target); err != nil {
			return false, fmt.Errorf("create synthetic junction %q: %w", item.Link, err)
		}
	}
	return true, nil
}

func validateFixtureJunctionPlan(root string, plan []fixtureJunction) error {
	for i := range plan {
		item := &plan[i]
		for _, name := range []*string{&item.Link, &item.Target} {
			if !isFixtureAgentPath(*name) {
				return fmt.Errorf("junction path %q is not a canonical path below fixture agents", *name)
			}
			*name = filepath.Join(root, filepath.FromSlash(*name))
		}
	}
	for i, item := range plan {
		for j, other := range plan {
			if i != j && (equalOrUnder(item.Link, other.Link) || equalOrUnder(other.Link, item.Link)) {
				return fmt.Errorf("nested or duplicate junction declarations: %q and %q", item.Link, other.Link)
			}
			// Test both directions against every link. It rules out an
			// indirect cycle in which A's target contains B and vice versa,
			// as well as targets actually reached through a link.
			if equalOrUnder(other.Link, item.Target) || equalOrUnder(item.Target, other.Link) {
				return fmt.Errorf("junction targets must be ordinary independent directories: %q overlaps %q", item.Target, other.Link)
			}
		}
		if err := plainFixtureDirectories(root, filepath.Dir(item.Link)); err != nil {
			return err
		}
		if err := plainFixtureDirectories(root, item.Target); err != nil {
			return err
		}
		if _, err := os.Lstat(item.Link); !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("fixture junction entry must not exist: %s", item.Link)
		}
	}
	return nil
}

func isFixtureAgentPath(s string) bool {
	if !fs.ValidPath(s) || !strings.HasPrefix(s, "agents/") || strings.ContainsAny(s, `:\<>"|?*`) {
		return false
	}
	for _, c := range strings.Split(s, "/") {
		if !filepath.IsLocal(c) || strings.TrimRight(c, ". ") != c ||
			strings.ContainsFunc(c, func(r rune) bool { return r < 0x20 }) {
			return false
		}
	}
	return true
}

func equalOrUnder(parent, target string) bool {
	rel, err := filepath.Rel(parent, target)
	return err == nil && rel != ".." && !filepath.IsAbs(rel) && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func plainFixtureDirectories(root, target string) error {
	rel, err := filepath.Rel(root, target)
	if err != nil || !equalOrUnder(root, target) {
		return fmt.Errorf("fixture directory %q is outside %q", target, root)
	}
	cursor := root
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		cursor = filepath.Join(cursor, part)
		info, err := fsutil.InspectNoFollow(cursor)
		if err != nil {
			return err
		}
		if !info.IsDir || info.Reparse {
			return fmt.Errorf("fixture junction path must use only ordinary directories: %s", cursor)
		}
	}
	return nil
}
