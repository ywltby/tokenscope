// diff-harness exports one instrumented Go query/SQLite evidence set from a
// synthetic workspace. Differential and replay tests orchestrate the engines.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ywltby/tokenscope/internal/core/acceptance"
	"github.com/ywltby/tokenscope/internal/core/golden"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
}

func run() error {
	f := flag.NewFlagSet("diff-harness", flag.ContinueOnError)
	root := f.String("workspace", "", "isolated fixture directory")
	now := f.String("now", "", "RFC3339 query and audit clock")
	tz := f.String("tz", "", "IANA query timezone")
	out := f.String("out", "", "new output file directly under fixture directory")
	if err := f.Parse(os.Args[1:]); err != nil {
		return err
	}
	if f.NArg() != 0 || !filepath.IsAbs(*root) || !filepath.IsAbs(*out) || *tz == "" {
		return errors.New("provide only --workspace <absolute dir> --now <RFC3339> --tz <zone> --out <absolute file>")
	}
	at, err := time.Parse(time.RFC3339Nano, *now)
	if err != nil {
		return err
	}
	conf, err := acceptance.ValidateAcceptanceEnv(*root, "", acceptance.BeforeSpawn)
	if err != nil {
		return err
	}
	clean := filepath.Clean(*out)
	name := filepath.Base(clean)
	if clean != *out || !strings.EqualFold(filepath.Dir(clean), conf.Root) || strings.ContainsAny(name, ":/\\") {
		return errors.New("golden output must be a new file directly under the guarded workspace")
	}
	if _, err = os.Lstat(clean); !os.IsNotExist(err) {
		return errors.New("golden output already exists or is not accessible")
	}
	data, err := golden.ExportWorkspace(context.Background(), conf.Root, at, *tz)
	if err != nil {
		return err
	}
	outFile, err := os.OpenFile(clean, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	enc := json.NewEncoder(outFile)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	return errors.Join(enc.Encode(data), outFile.Close())
}
