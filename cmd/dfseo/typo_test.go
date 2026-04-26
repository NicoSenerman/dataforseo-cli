package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

// TestTypoSuggester_DidYouMean verifies FR-006: an unknown subcommand surfaces
// Cobra's "Did you mean this?" hint with the closest match (Levenshtein <= 2).
//
// We don't drive the real rootCmd here — that would require resetting every
// global the registry installer touches. Instead, we build a minimal cobra
// tree that mirrors the relevant config (SuggestionsMinimumDistance set the
// same way) and assert the produced error string carries the suggestion.
//
// The integration with main.go's emitError path is covered indirectly: the
// suggestion text lands inside err.Error() which is then funneled into
// status_message via errs.NewUsage(err.Error()) in emitError.
func TestTypoSuggester_DidYouMean(t *testing.T) {
	root := &cobra.Command{
		Use:                        "dfseo",
		SilenceUsage:               true,
		SilenceErrors:              true,
		SuggestionsMinimumDistance: 2,
	}
	root.AddCommand(&cobra.Command{Use: "serp", Run: func(*cobra.Command, []string) {}})
	root.AddCommand(&cobra.Command{Use: "labs", Run: func(*cobra.Command, []string) {}})
	root.AddCommand(&cobra.Command{Use: "backlinks", Run: func(*cobra.Command, []string) {}})

	var buf bytes.Buffer
	root.SetOut(&buf)
	root.SetErr(&buf)
	root.SetArgs([]string{"srp"})

	err := root.Execute()
	if err == nil {
		t.Fatal("expected unknown-command error, got nil")
	}
	msg := err.Error()
	if !strings.Contains(msg, "unknown command") {
		t.Fatalf("expected unknown-command text, got: %q", msg)
	}
	if !strings.Contains(msg, "Did you mean") {
		t.Fatalf("expected 'Did you mean' suggestion, got: %q", msg)
	}
	if !strings.Contains(msg, "serp") {
		t.Fatalf("expected suggestion 'serp' for input 'srp', got: %q", msg)
	}
}

// TestRootCmd_SuggestionsConfigured guards against a future refactor accidentally
// disabling suggestions. The config lives on rootCmd directly because that's
// where it has to be — Cobra reads it during arg matching.
func TestRootCmd_SuggestionsConfigured(t *testing.T) {
	if rootCmd.DisableSuggestions {
		t.Fatal("rootCmd.DisableSuggestions must remain false for FR-006")
	}
	if rootCmd.SuggestionsMinimumDistance != 2 {
		t.Fatalf("rootCmd.SuggestionsMinimumDistance = %d, want 2 (FR-006)",
			rootCmd.SuggestionsMinimumDistance)
	}
}
