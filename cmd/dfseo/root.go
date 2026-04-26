package main

import (
	"fmt"
	"os"
	"time"

	"github.com/KLIXPERT-io/dataforseo-cli/internal/cache"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/cli"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/logs"
	"github.com/spf13/cobra"
)

// activeStore is the process-wide cache handle populated by PersistentPreRunE.
// Synthesized RunE closures and the `call` command read it directly. nil is a
// valid value — it means "cache init failed, fall back to no-cache behavior"
// and the consumers handle that branch.
var activeStore *cache.Store

// activeLogger is the process-wide request-log writer (FR-041). Always
// non-nil after init() runs — falls back to logs.NoopWriter{} when the
// log directory cannot be opened, so call sites never have to nil-check.
var activeLogger logs.Writer = logs.NoopWriter{}

var rootCmd = &cobra.Command{
	Use:   "dfseo",
	Short: "Token-efficient CLI for the DataForSEO v3 API",
	Long: `dfseo is a single-binary CLI that wraps the DataForSEO v3 API behind a
hierarchical command tree. It defaults to TOON output, strips envelope noise,
supports JSONPath filtering, and caches raw responses on disk so repeat queries
and filter iterations hit zero network and zero credits.

Designed for LLM agents and CLI-native developers alike: every subcommand's
--help includes flags, credit hints, and a redacted response sample so a call
can be constructed without a trial request.`,
	SilenceUsage:  true,
	SilenceErrors: true,
	// SuggestionsMinimumDistance is set explicitly (FR-006). Cobra defaults to
	// 2 lazily on first call, but pinning it here makes the typo-suggestion
	// behavior contract-tested rather than incidental.
	SuggestionsMinimumDistance: 2,
	PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
		// FR-043: when --log-off is set, advertise it via env var so the
		// (sibling-wave) request log writer can short-circuit without a flag
		// threaded through every call site. Setting it here means tests that
		// flip cli.Active.LogOff directly still need to set the env var
		// themselves — that's intentional, the env is the public contract.
		if cli.Active.LogOff {
			_ = os.Setenv(cli.EnvLogOff, "1")
		}

		// Open the cache store and trigger opportunistic GC (FR-022). Errors
		// are intentionally swallowed unless --verbose — the CLI must stay
		// usable even when the cache dir can't be opened (e.g. read-only FS).
		if store, err := cache.New(cache.Options{}); err != nil {
			if cli.Active.Verbose {
				fmt.Fprintf(cmd.ErrOrStderr(), "dfseo: cache disabled: %v\n", err)
			}
		} else {
			activeStore = store
			if _, gerr := store.GC(); gerr != nil && cli.Active.Verbose {
				fmt.Fprintf(cmd.ErrOrStderr(), "dfseo: cache GC: %v\n", gerr)
			}
		}
		// Open the request log (FR-041). On failure we fall back to a
		// no-op writer so the CLI stays usable on read-only filesystems.
		if w, err := logs.New(); err != nil {
			if cli.Active.Verbose {
				fmt.Fprintf(cmd.ErrOrStderr(), "dfseo: request log disabled: %v\n", err)
			}
		} else {
			activeLogger = w
		}
		return nil
	},
}

func init() {
	g := cli.Active
	p := rootCmd.PersistentFlags()

	p.StringVar(&g.Format, "format", "toon", "output format: toon|json|table")
	p.StringVar(&g.Filter, "filter", "",
		`JSONPath filter (strongly preferred — cuts tokens and noise). `+
			`Regex: =~/pattern/i (Perl-style, preferred) or =~ "(?i)pattern" (ojg-native). `+
			`Targets the stripped result by default; paths starting with envelope keys (tasks, status_code, ...) auto-skip the strip.`)
	p.BoolVar(&g.Raw, "raw", false, "emit full DataForSEO envelope (no strip)")
	p.BoolVar(&g.Sandbox, "sandbox", false, "route to sandbox.dataforseo.com")
	p.BoolVar(&g.Live, "live", false, "route to api.dataforseo.com (overrides config default)")
	p.BoolVar(&g.NoCache, "no-cache", false, "bypass cache read and write")
	p.DurationVar(&g.CacheTTL, "cache-ttl", 24*time.Hour, "cache TTL for this invocation (0 = no cache)")
	p.BoolVarP(&g.Verbose, "verbose", "v", false, "print redacted HTTP request/response to stderr")
	p.IntVar(&g.Limit, "limit", 10, "truncate list-typed results (0 = unlimited)")
	p.BoolVar(&g.Summary, "summary", false, "emit aggregate fields and first --limit items only (FR-015)")
	p.BoolVar(&g.LogOff, "log-off", false, "disable request log for this invocation (FR-043)")
	p.BoolVar(&g.Stats, "stats", false, "force the FR-017 telemetry line on stderr (auto-detected for TTYs)")

	rootCmd.AddCommand(versionCmd)
	rootCmd.AddCommand(completionCmd)
}
