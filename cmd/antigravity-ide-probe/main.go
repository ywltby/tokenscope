// Command antigravity-ide-probe performs an explicit, read-only development
// check. It has no default root and never launches external processes.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"io"
	"os"
	"time"

	ide "github.com/ywltby/tokenscope/internal/core/source/antigravityide"
)

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	code := run(ctx, os.Args[1:], os.Stdout)
	cancel()
	os.Exit(code)
}

type inspectReport struct {
	Layout    string
	Inventory ide.Inventory
}

func run(ctx context.Context, args []string, out io.Writer) int {
	flags := flag.NewFlagSet("probe", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	inspect := flags.Bool("inspect", false, "")
	direct := flags.Bool("direct", false, "")
	dir := flags.String("conversations", "", "")
	fail := func(msg string) int { _ = json.NewEncoder(out).Encode(map[string]string{"error": msg}); return 1 }
	const usage = "use -inspect -conversations ABSOLUTE_PATH or -direct -conversations ABSOLUTE_PATH"
	if flags.Parse(args) != nil || flags.NArg() != 0 {
		return fail(usage)
	}
	if *inspect == *direct {
		return fail(usage)
	}
	if *dir == "" {
		return fail(usage)
	}
	if *direct {
		result, err := ide.InspectDirect(ctx, *dir)
		if err != nil {
			return fail("unavailable, unsafe, changed or unsupported input")
		}
		if json.NewEncoder(out).Encode(struct {
			Direct ide.DirectInventory
		}{result}) != nil {
			return 1
		}
		return 0
	}
	var result inspectReport
	var err error
	result.Inventory, err = ide.Inspect(ctx, *dir)
	if err != nil {
		return fail("unavailable, unsafe, changed or oversized input")
	}
	result.Layout = "unverified"
	if result.Inventory.Files == 0 {
		result.Layout = "no-files"
	}
	if json.NewEncoder(out).Encode(result) != nil {
		return 1
	}
	return 0
}
