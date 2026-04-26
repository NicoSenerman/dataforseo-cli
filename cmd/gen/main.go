// Command gen is the OpenAPI-seeded registry generator (FR-003). It is
// invoked at developer / CI time via `make generate-registry` to refresh
// /registry/*.yaml from the upstream DataForSEO OpenAPI YAML, preserving
// manually-curated fields across regenerations.
//
// This binary is intentionally not part of the runtime CLI. The shipped
// `dfseo` binary stays self-contained and never reaches out to the OpenAPI
// spec at runtime — that's a build-time-only concern (PRD §7).
//
// Flags:
//
//	--spec      <path-or-url>  Source OpenAPI YAML. Defaults to the upstream
//	                            URL pinned in PRD §14. Local paths are useful
//	                            for offline regeneration and CI fixtures.
//	--out-dir   <dir>           Registry directory to merge into. Default
//	                            "registry".
//	--dry-run                   Print per-file change counts without writing.
//	--timeout   <duration>      HTTP fetch timeout for remote specs. Default
//	                            60s.
package main

import (
	"context"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/KLIXPERT-io/dataforseo-cli/internal/openapigen"
)

func main() {
	var (
		spec    = flag.String("spec", "", "OpenAPI source path or URL (defaults to upstream pinned URL)")
		outDir  = flag.String("out-dir", "registry", "Registry output directory")
		dryRun  = flag.Bool("dry-run", false, "Print changes without writing")
		timeout = flag.Duration("timeout", 60*time.Second, "HTTP fetch timeout")
	)
	flag.Usage = func() {
		fmt.Fprintln(flag.CommandLine.Output(), "Usage: gen [flags]")
		fmt.Fprintln(flag.CommandLine.Output(), "")
		fmt.Fprintln(flag.CommandLine.Output(), "Refresh /registry/*.yaml from the DataForSEO OpenAPI spec, preserving curated fields.")
		fmt.Fprintln(flag.CommandLine.Output(), "")
		fmt.Fprintln(flag.CommandLine.Output(), "Flags:")
		flag.PrintDefaults()
	}
	flag.Parse()

	// Cancel on SIGINT/SIGTERM so a stuck network fetch doesn't wedge CI.
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	opts := openapigen.Options{
		Spec:       *spec,
		OutDir:     *outDir,
		DryRun:     *dryRun,
		Stdout:     os.Stdout,
		Stderr:     os.Stderr,
		HTTPClient: &http.Client{Timeout: *timeout},
	}

	if _, err := openapigen.Run(ctx, opts); err != nil {
		fmt.Fprintln(os.Stderr, "gen: error:", err)
		os.Exit(1)
	}
}
