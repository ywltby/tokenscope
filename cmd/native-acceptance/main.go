package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"

	"github.com/ywltby/tokenscope/internal/e2e"
)

func main() {
	var o e2e.Options
	flag.StringVar(&o.Repo, "repo", ".", "checkout root")
	flag.StringVar(&o.Name, "scenario", "all", "scenario or all")
	flag.StringVar(&o.Probe, "contract-probe", "", "run one directed contract probe of the selected scenario, not the full scene")
	flag.StringVar(&o.Exe, "exe", "build/acceptance/tokenscope.exe", "controlled acceptance executable")
	flag.StringVar(&o.BuildRecord, "build-record", "qa-artifacts/acceptance-build/build-record.json", "controlled build record")
	flag.StringVar(&o.Out, "out", "qa-artifacts/go-native-e2e", "evidence directory")
	flag.StringVar(&o.Root, "root", os.Getenv("TOKENSCOPE_ACCEPTANCE_ROOT"), "existing isolated root for a single scenario")
	flag.StringVar(&o.Endpoint, "endpoint", os.Getenv("MYGO_AUTOMATION"), "AF_UNIX path under an explicitly supplied root")
	list := flag.Bool("list", false, "list the native scenarios")
	flag.DurationVar(&o.Timeout, "timeout", 0, "execution cap per scene or subscene, excluding protected data verification (default 3m)")
	flag.Parse()
	if *list {
		fmt.Println(strings.Join(e2e.Scenarios(), "\n"))
		return
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()
	evidence, err := e2e.Run(ctx, o)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if o.Probe != "" {
		fmt.Printf("validated directed contract probe %s (%d contracts)\n", o.Probe, len(evidence.Proofs))
		return
	}
	fmt.Printf("%d native scenarios, %d interaction contracts, real-data fingerprint unchanged: %v\n", len(evidence.Scenarios), len(evidence.Proofs), evidence.RealUnchanged)
}
