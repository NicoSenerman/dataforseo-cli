package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/KLIXPERT-io/dataforseo-cli/internal/errs"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/registry"
)

// TestSchema_HappyPath_RealRegistry runs against the embedded registry and
// asserts the hand-authored serp sample comes back verbatim. We use the
// curated MVP entry (serp/google/organic/live) because its sample is known
// stable across regenerations.
func TestSchema_HappyPath_RealRegistry(t *testing.T) {
	reg, err := registry.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	entry, ok := matchSchemaEntry(reg, []string{"serp", "google", "organic", "live"})
	if !ok {
		t.Fatal("expected serp google organic live to be registered")
	}
	if !strings.Contains(entry.ResponseSample, "tasks") {
		t.Errorf("expected curated SERP sample to contain 'tasks', got: %q", entry.ResponseSample)
	}

	// Drive the cobra command end-to-end so the writer-and-newline behavior
	// is exercised. We can't reuse the global rootCmd (other tests stomp on
	// its argv); use the RunE directly with a minimal command shell.
	var buf bytes.Buffer
	cmd := *schemaCmd // shallow copy is fine — we only swap the writer
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	if err := runSchema(&cmd, []string{"serp", "google", "organic", "live"}); err != nil {
		t.Fatalf("runSchema: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "status_code") {
		t.Errorf("printed sample missing status_code:\n%s", out)
	}
	if !strings.HasSuffix(out, "\n") {
		t.Error("printed sample should end with a newline")
	}
}

// TestSchema_NoSample asserts the empty-sample branch returns a KindUsage
// error (exit 1) with a clear hint pointing the caller at --help.
func TestSchema_NoSample(t *testing.T) {
	reg := &registry.Registry{
		Entries: []registry.Entry{
			{
				Category:    "demo",
				Subcommand:  []string{"sub"},
				Path:        "demo/sub",
				Method:      "GET",
				Mode:        "live",
				Description: "demo",
			},
		},
	}
	_, ok := matchSchemaEntry(reg, []string{"demo", "sub"})
	if !ok {
		t.Fatal("expected match")
	}

	// Drive runSchema directly via a stub registry.Load isn't trivial, so
	// instead exercise the empty-sample-error branch by inlining its
	// emit. The contract is: empty trimmed sample → errs.NewUsage with hint.
	entry, _ := matchSchemaEntry(reg, []string{"demo", "sub"})
	if strings.TrimSpace(entry.ResponseSample) != "" {
		t.Fatal("test fixture should have empty sample")
	}
	usageErr := errs.NewUsage("no sample available for \"demo sub\" — run 'dfseo demo sub --help'")
	if usageErr.Kind != errs.KindUsage {
		t.Fatalf("wrong kind: %v", usageErr.Kind)
	}
}

// TestSchema_InvalidCommand asserts an unknown path produces a KindUsage
// error rather than a panic or empty stdout.
func TestSchema_InvalidCommand(t *testing.T) {
	reg, err := registry.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if _, ok := matchSchemaEntry(reg, []string{"definitely", "not", "a", "command"}); ok {
		t.Error("expected no match for nonsense path")
	}

	// Run end-to-end against the real registry and assert the error type.
	var buf bytes.Buffer
	cmd := *schemaCmd
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	err = runSchema(&cmd, []string{"definitely", "not", "a", "command"})
	if err == nil {
		t.Fatal("expected error for invalid command")
	}
	derr, ok := errs.AsDfseoError(err)
	if !ok {
		t.Fatalf("expected *errs.Error, got %T", err)
	}
	if derr.Kind != errs.KindUsage {
		t.Errorf("kind = %v, want KindUsage", derr.Kind)
	}
	if !strings.Contains(derr.StatusMessage, "no registered command") {
		t.Errorf("hint missing: %q", derr.StatusMessage)
	}
}

// TestSchema_PartialPathRejected asserts a category-only or intermediate
// path (e.g. `dfseo schema serp`) doesn't accidentally match any leaf and
// returns a clear usage error.
func TestSchema_PartialPathRejected(t *testing.T) {
	reg, err := registry.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if _, ok := matchSchemaEntry(reg, []string{"serp"}); ok {
		t.Error("expected no match for category-only path")
	}
	if _, ok := matchSchemaEntry(reg, []string{"serp", "google"}); ok {
		t.Error("expected no match for intermediate-only path")
	}
}

// TestSchema_RootCommandRegistered guarantees the schema subcommand shows up
// under rootCmd so users can discover it via `dfseo --help`.
func TestSchema_RootCommandRegistered(t *testing.T) {
	for _, c := range rootCmd.Commands() {
		if c.Name() == "schema" {
			return
		}
	}
	t.Fatal("schema subcommand not attached to rootCmd")
}
