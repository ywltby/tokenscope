package e2e

import (
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

func recycleCase(repo, root string) error {
	parent := filepath.Join(repo, "target", "_g")
	if !filepath.IsAbs(root) || filepath.Dir(root) != parent || !strings.HasPrefix(filepath.Base(root), "e-") {
		return fmt.Errorf("refusing to recycle unknown fixture root %q", root)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "python", "-B", "-X", "utf8", "-c", recycleCaseScript, root, parent)
	noLaunchConsole(cmd)
	cmd.Dir = repo
	if b, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("recycle fixture %s (retained on failure): %w: %s", root, err, strings.TrimSpace(string(b)))
	}
	return nil
}

// Check redirect witnesses without traversing them before invoking the
// repository's Recycle Bin helper on the whole, newly allocated sandbox.
const recycleCaseScript = `
from pathlib import Path
import os, stat, sys
from scripts.windows_recycle_target import recycle_directory

root, parent = (Path(p) for p in sys.argv[1:])
reparse = stat.FILE_ATTRIBUTE_REPARSE_POINT
if (root.parent != parent or not root.name.startswith("e-") or
    root.resolve(strict=True) != root or parent.resolve(strict=True) != parent or
    os.lstat(root).st_file_attributes & reparse or os.lstat(parent).st_file_attributes & reparse):
    raise OSError("unsafe native acceptance recycle boundary")
pending, redirects = [root], []
while pending:
    with os.scandir(pending.pop()) as children:
        for entry in children:
            p = Path(entry.path)
            info = entry.stat(follow_symlinks=False)
            if info.st_file_attributes & reparse:
                if info.st_reparse_tag == 0x80000023:
                    continue
                if info.st_reparse_tag not in (0xA0000003, 0xA000000C):
                    raise OSError("unexpected reparse tag")
                redirects.append(p)
            elif entry.is_dir(follow_symlinks=False):
                pending.append(p)
            elif os.lstat(p).st_nlink != 1:
                raise OSError("unexpected linked file")
for path in redirects:
    dest = path.resolve(strict=True)
    if root not in dest.parents or dest in path.parents or any(
            link == dest or link in dest.parents for link in redirects):
        raise OSError("refusing to recycle a redirect outside the disposable sandbox")
recycle_directory(root, parent)
`
