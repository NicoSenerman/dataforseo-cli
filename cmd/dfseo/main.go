package main

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/KLIXPERT-io/dataforseo-cli/internal/cache"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/cli"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/config"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/errs"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/logs"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/pipeline"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/registry"
)

func main() {
	// Install synthesized subcommands before Execute. A load failure exits 7
	// via the structured-error formatter so agents see a recognizable envelope
	// rather than a cobra usage dump.
	if err := installRegistry(); err != nil {
		emitError(err)
		os.Exit(errs.ExitCode(err))
	}

	if err := rootCmd.Execute(); err != nil {
		// Specific subcommands (e.g. `task wait` on Ctrl-C) carry their own
		// exit code via an ExitCode() int method. They have already written
		// any user-facing hint to stderr, so we don't run emitError on them —
		// a structured envelope on top would just be noise.
		if coder, ok := err.(interface{ ExitCode() int }); ok {
			os.Exit(coder.ExitCode())
		}
		emitError(err)
		os.Exit(errs.ExitCode(err))
	}

	// FR-017: emit the telemetry line on stderr if a leaf RunE recorded one
	// AND the gate (TTY OR --stats) is open. Errors writing to stderr are
	// silently dropped — telemetry must never affect exit status.
	if t := cli.LastTelemetry; t != nil && t.ShouldEmit(os.Stderr, cli.Active.Stats) {
		_, _ = t.Emit(os.Stderr)
	}
}

// installRegistry loads the embedded YAML and attaches synthesized commands to
// rootCmd. The config is best-effort — if it's absent we fall back to defaults
// so `dfseo --help` works pre-init. Credential loading is deferred until a
// command actually runs.
func installRegistry() error {
	reg, err := registry.Load()
	if err != nil {
		return err
	}
	cfg, err := config.Load()
	if err != nil {
		// A broken config.json shouldn't keep the user from seeing help — fall
		// back to defaults. The actual RunE will re-attempt config.Load and
		// surface the error at call time if they try to invoke an endpoint.
		cfg = config.Default()
	}
	// StoreProvider closes over activeStore so the RunE sees whatever the
	// PersistentPreRunE populated, not the nil value at Install time.
	deps := registry.Deps{
		Cfg:           cfg,
		Globals:       cli.Active,
		NewClient:     registry.DefaultClientFactory,
		StoreProvider: func() *cache.Store { return activeStore },
		TasksProvider: openTaskStore,
		// Logger closes over activeLogger so the RunE sees whatever the
		// PersistentPreRunE populated, not the no-op default.
		Logger: loggerProxy{},
	}
	return registry.Install(rootCmd, reg, deps)
}

// loggerProxy reads activeLogger lazily so a synthesized RunE that runs
// after PersistentPreRunE picks up the populated FileWriter rather than
// the install-time NoopWriter snapshot.
type loggerProxy struct{}

// Write delegates to the process-wide activeLogger.
func (loggerProxy) Write(ctx context.Context, e logs.Entry) {
	activeLogger.Write(ctx, e)
}

// emitError writes the FR-044 structured error to stdout, routed through the
// pipeline formatter so --format is honored. Errors go on stdout (same as
// success) so piped consumers (LLMs, jq) read a single stream.
func emitError(err error) {
	opts := pipeline.Options{
		Format: cli.Active.Format,
	}
	// If cobra rejected the flags before PersistentPreRunE fired, cli.Active
	// is still zero-valued (Format == ""), which the formatter would interpret
	// as TOON. For pre-parse errors default to JSON instead — it's the most
	// obviously-structured output and the safest thing for an LLM caller to
	// parse when it can't yet have inspected --format.
	if strings.TrimSpace(opts.Format) == "" {
		opts.Format = "json"
	}
	out := pipeline.FormatError(err, opts)
	fmt.Print(string(out))
	if !strings.HasSuffix(string(out), "\n") {
		fmt.Println()
	}
}
