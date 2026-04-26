package main

import (
	"os"
	"testing"

	"github.com/KLIXPERT-io/dataforseo-cli/internal/cli"
)

// TestLogOff_PreRunSetsEnvVar exercises the FR-043 plumbing path: when the
// global flag is true at PersistentPreRunE time, the DFSEO_LOG_OFF env var
// must be set so a sibling-wave request log writer (no shared import) can
// short-circuit.
func TestLogOff_PreRunSetsEnvVar(t *testing.T) {
	// Snapshot + restore so this test doesn't leak into siblings.
	prev, had := os.LookupEnv(cli.EnvLogOff)
	t.Cleanup(func() {
		if had {
			_ = os.Setenv(cli.EnvLogOff, prev)
		} else {
			_ = os.Unsetenv(cli.EnvLogOff)
		}
	})
	_ = os.Unsetenv(cli.EnvLogOff)
	prevLogOff := cli.Active.LogOff
	cli.Active.LogOff = true
	t.Cleanup(func() { cli.Active.LogOff = prevLogOff })

	// Drive the configured PreRunE directly. We avoid full Execute() because
	// it would also trigger registry install + cache GC; the PreRunE is the
	// unit under test for FR-043.
	if rootCmd.PersistentPreRunE == nil {
		t.Fatal("rootCmd.PersistentPreRunE missing — FR-043 wiring lost")
	}
	if err := rootCmd.PersistentPreRunE(rootCmd, nil); err != nil {
		t.Fatalf("PreRunE: %v", err)
	}
	if got := os.Getenv(cli.EnvLogOff); got != "1" {
		t.Fatalf("expected %s=1, got %q", cli.EnvLogOff, got)
	}
}

// TestLogOff_FlagBound ensures the flag stays registered (catches an
// accidental delete during a refactor). Cobra's flag set is the source of
// truth — looking it up by name is the contract test.
func TestLogOff_FlagBound(t *testing.T) {
	f := rootCmd.PersistentFlags().Lookup("log-off")
	if f == nil {
		t.Fatal("--log-off persistent flag missing (FR-043)")
	}
}

// TestStats_FlagBound mirrors the log-off test for --stats so the FR-017
// surface stays intact.
func TestStats_FlagBound(t *testing.T) {
	f := rootCmd.PersistentFlags().Lookup("stats")
	if f == nil {
		t.Fatal("--stats persistent flag missing (FR-017)")
	}
}
