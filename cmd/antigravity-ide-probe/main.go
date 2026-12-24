// Command antigravity-ide-probe performs an explicit, read-only development
// check. It has no default root and never launches or connects to a server.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"flag"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	ide "github.com/ywltby/tokenscope/internal/core/source/antigravityide"
)

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	code := run(ctx, os.Args[1:], os.Stdin, os.Stdout)
	cancel()
	os.Exit(code)
}

type report struct {
	Layout       string
	Inventory    ide.Inventory
	Installation *installation `json:",omitempty"`
}
type installation struct {
	Version, ExtensionSHA256, ServiceSHA256 string
	KnownPrefixes                           bool
}

func run(ctx context.Context, args []string, in io.Reader, out io.Writer) int {
	flags := flag.NewFlagSet("probe", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	inspect := flags.Bool("inspect", false, "")
	direct := flags.Bool("direct", false, "")
	verify := flags.Bool("verify", false, "")
	compare := flags.Bool("compare", false, "")
	dir := flags.String("conversations", "", "")
	app := flags.String("app", "", "")
	fail := func(msg string) int { _ = json.NewEncoder(out).Encode(map[string]string{"error": msg}); return 1 }
	if flags.Parse(args) != nil || flags.NArg() != 0 {
		return fail("use one of -inspect -conversations ABSOLUTE_PATH [-app RESOURCES_APP], -direct -conversations ABSOLUTE_PATH [-app RESOURCES_APP], or -verify / -compare with projected JSON lines on stdin")
	}
	modes := 0
	for _, enabled := range []bool{*inspect, *direct, *verify, *compare} {
		if enabled {
			modes++
		}
	}
	if modes != 1 {
		return fail("use one of -inspect -conversations ABSOLUTE_PATH [-app RESOURCES_APP], -direct -conversations ABSOLUTE_PATH [-app RESOURCES_APP], or -verify / -compare with projected JSON lines on stdin")
	}
	if !*inspect && !*direct && (*dir != "" || *app != "") {
		return fail("use -verify / -compare with projected JSON lines on stdin")
	}
	if (*inspect || *direct) && *dir == "" {
		return fail("use -inspect or -direct with -conversations ABSOLUTE_PATH")
	}
	if *verify || *compare {
		summary, ok := verifyInput(ctx, in, *compare)
		if !ok {
			return fail("invalid or conflicting projection")
		}
		if json.NewEncoder(out).Encode(summary) != nil {
			return 1
		}
		return 0
	}
	if *direct {
		var r struct {
			Direct       ide.DirectInventory
			Installation *installation `json:",omitempty"`
		}
		if *app != "" {
			r.Installation = checkInstall(ctx, *app)
			if r.Installation == nil {
				return fail("unavailable or unsupported IDE installation")
			}
		}
		var err error
		r.Direct, err = ide.InspectDirect(ctx, *dir)
		if err != nil {
			return fail("unavailable, unsafe, changed or unsupported input")
		}
		if json.NewEncoder(out).Encode(r) != nil {
			return 1
		}
		return 0
	}
	var r report
	if *app != "" {
		r.Installation = checkInstall(ctx, *app)
		if r.Installation == nil {
			return fail("unavailable or unsupported IDE installation")
		}
	}
	var err error
	r.Inventory, err = ide.Inspect(ctx, *dir)
	if err != nil {
		return fail("unavailable, unsafe, changed or oversized input")
	}
	r.Layout = "unverified"
	if r.Inventory.Files == 0 {
		r.Layout = "no-files"
	}
	if json.NewEncoder(out).Encode(r) != nil {
		return 1
	}
	return 0
}

// The two short prefixes from the historical investigation are comparison
// evidence only. Matching them never grants permission to run a binary.
func checkInstall(ctx context.Context, app string) *installation {
	var product struct {
		IDEVersion string `json:"ideVersion"`
	}
	if ide.WithStableFile(ctx, filepath.Join(app, "product.json"), 4<<20, func(b []byte) error {
		return jsonv2.Unmarshal(b, &product)
	}) != nil || product.IDEVersion != ide.Version {
		return nil
	}
	ext := filepath.Join(app, "extensions", "antigravity")
	digest := func(path string) string {
		var sha string
		if ide.WithStableFile(ctx, path, 512<<20, func(b []byte) error {
			sum := sha256.Sum256(b)
			sha = hex.EncodeToString(sum[:])
			return nil
		}) != nil {
			return ""
		}
		return sha
	}
	a := digest(filepath.Join(ext, "dist", "extension.js"))
	b := digest(filepath.Join(ext, "bin", "language_server_windows_x64.exe"))
	if a == "" || b == "" {
		return nil
	}
	return &installation{product.IDEVersion, a, b, strings.HasPrefix(a, "d6aadf72cb14") && strings.HasPrefix(b, "0b29e768b607")}
}
