package e2e

import (
	"context"
	"crypto/sha256"
	"debug/buildinfo"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

const BuildCommand = "go build -tags mygo_nowebview,acceptance -o build/acceptance/tokenscope.exe ./cmd/tokenscope"

type BuildRecord struct {
	Kind         string   `json:"kind"`
	ArtifactPath string   `json:"artifact_path"`
	ArtifactSHA  string   `json:"artifact_sha256"`
	BuildCommand string   `json:"build_command"`
	Tags         []string `json:"tags"`
	SourceCommit string   `json:"source_commit"`
	TreeClean    *bool    `json:"tree_clean"`
	Builder      string   `json:"builder"`
	Identity     string   `json:"build_identity,omitempty"`
}

func verifyBuild(ctx context.Context, opt Options) (b BuildRecord, err error) {
	if err = limitJSON(opt.BuildRecord, &b); err != nil {
		return b, fmt.Errorf("read acceptance build record: %w", err)
	}
	pinned := filepath.Join(opt.Repo, "build", "acceptance", "tokenscope.exe")
	if b.Kind != "tokenscope-acceptance-build" || b.BuildCommand != BuildCommand ||
		!slices.Equal(b.Tags, []string{"mygo_nowebview", "acceptance"}) || b.TreeClean == nil ||
		(b.Builder != "ci" && b.Builder != "local") ||
		!strings.EqualFold(filepath.Clean(b.ArtifactPath), pinned) || !strings.EqualFold(opt.Exe, pinned) {
		return b, errors.New("build record does not describe the controlled Go acceptance executable")
	}
	if (b.Builder == "ci" || os.Getenv("GITHUB_ACTIONS") == "true") && !*b.TreeClean {
		return b, errors.New("CI requires a clean acceptance build")
	}
	cmd := exec.CommandContext(ctx, "git", "rev-parse", "HEAD")
	cmd.Dir = opt.Repo
	hash, err := cmd.Output()
	if err != nil {
		return b, err
	}
	if len(b.SourceCommit) != 40 || strings.TrimSpace(string(hash)) != b.SourceCommit {
		return b, errors.New("acceptance build HEAD does not match checkout")
	}
	sha, err := fileSHA(opt.Exe)
	if err != nil {
		return b, err
	}
	if sha != b.ArtifactSHA {
		return b, errors.New("acceptance executable hash mismatch")
	}
	info, err := buildinfo.ReadFile(opt.Exe)
	if err != nil {
		return b, err
	}
	if info.Path != "github.com/ywltby/tokenscope/cmd/tokenscope" {
		return b, errors.New("unexpected Go entrypoint")
	}
	fields := map[string]string{}
	for _, v := range info.Settings {
		fields[v.Key] = v.Value
	}
	if fields["GOOS"] != "windows" || fields["CGO_ENABLED"] != "0" || fields["-tags"] != "mygo_nowebview,acceptance" {
		return b, errors.New("unexpected acceptance binary build parameters")
	}
	for _, d := range info.Deps {
		if d.Path == "github.com/egoist/mygo" && d.Version == "v0.11.1" && d.Replace == nil {
			b.Identity = "assumed"
			return b, nil
		}
	}
	return b, errors.New("acceptance binary must use unchanged MyGo v0.11.1")
}

func fileSHA(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	_, err = io.Copy(h, f)
	err = errors.Join(err, f.Close())
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
