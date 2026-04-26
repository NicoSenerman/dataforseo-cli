package openapigen

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KLIXPERT-io/dataforseo-cli/internal/registry"
	"gopkg.in/yaml.v3"
)

// sampleSpec is a small but spec-shape-correct OpenAPI fixture covering
// one POST endpoint with a response example. Used by the runner tests so
// they don't have to load the full 91k-line upstream spec.
const sampleSpec = `
openapi: 3.0.1
info:
  title: Sample Test Spec
  version: '0.1'
paths:
  /v3/serp/google/organic/live/regular:
    post:
      tags: [Serp]
      operationId: GoogleOrganicLiveRegular
      summary: Live Google organic SERP, regular cost tier
      requestBody:
        content:
          application/json:
            schema:
              type: array
              items:
                type: object
                properties:
                  keyword: { type: string }
      responses:
        '200':
          description: Successful operation
          content:
            application/json:
              schema:
                type: object
                example:
                  status_code: 20000
                  tasks:
                    - id: "01010101-0000-0000-0000-000000000000"
                      result:
                        - keyword: pizza
                          items:
                            - {type: organic, rank: 1}
                            - {type: organic, rank: 2}
  /v3/labs/keyword_overview/live:
    post:
      tags: [DataforseoLabs]
      operationId: LabsKeywordOverviewLive
      summary: Labs keyword overview live
      requestBody:
        content:
          application/json:
            schema:
              type: array
              items:
                type: object
                properties:
                  keyword: { type: string }
      responses:
        '200':
          description: Successful operation
          content:
            application/json:
              schema:
                type: object
                properties:
                  status_code: { type: integer }
                  tasks:
                    type: array
                    items:
                      type: object
                      properties:
                        id: { type: string }
                        result:
                          type: array
                          items:
                            type: object
                            properties:
                              keyword: { type: string }
`

// TestRunSamples_DryRunFromSpec writes a small fixture registry, runs the
// generator in dry-run mode, and asserts:
//   - per-file counts are reported
//   - no file is touched on disk (atime-style: byte-equality before/after)
//   - the curated (already-populated) entry isn't overwritten
//   - the empty entry would have been populated from the spec example
func TestRunSamples_DryRunFromSpec(t *testing.T) {
	tmp := t.TempDir()

	specPath := filepath.Join(tmp, "spec.yaml")
	if err := os.WriteFile(specPath, []byte(sampleSpec), 0o644); err != nil {
		t.Fatal(err)
	}
	regDir := filepath.Join(tmp, "registry")
	if err := os.MkdirAll(regDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// One file with two entries: one already-curated, one empty.
	priorYAML := `entries:
  - category: serp
    subcommand: [google, organic, live]
    path: serp/google/organic/live/regular
    method: POST
    mode: live
    description: live serp
    response_sample: "CURATED — DO NOT OVERWRITE"
  - category: labs
    subcommand: [google, keyword-overview, live]
    path: labs/keyword_overview/live
    method: POST
    mode: live
    description: labs overview
    response_sample: ""
`
	regPath := filepath.Join(regDir, "demo.yaml")
	if err := os.WriteFile(regPath, []byte(priorYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(regPath)
	if err != nil {
		t.Fatal(err)
	}

	var stdout bytes.Buffer
	stats, err := RunSamples(context.Background(), SamplesOptions{
		RegistryDir: regDir,
		Spec:        specPath,
		DryRun:      true,
		Stdout:      &stdout,
		Stderr:      &bytes.Buffer{},
	})
	if err != nil {
		t.Fatalf("RunSamples: %v\nstdout=%s", err, stdout.String())
	}
	if stats.Examined != 2 {
		t.Errorf("examined = %d, want 2", stats.Examined)
	}
	if stats.Skipped != 1 {
		t.Errorf("skipped = %d, want 1 (curated)", stats.Skipped)
	}
	if stats.FromSpec != 1 {
		t.Errorf("from_spec = %d, want 1", stats.FromSpec)
	}
	if stats.Untouched != 0 {
		t.Errorf("untouched = %d, want 0", stats.Untouched)
	}

	if !strings.Contains(stdout.String(), "demo.yaml") {
		t.Errorf("missing per-file line:\n%s", stdout.String())
	}
	if !strings.Contains(stdout.String(), "would-write") {
		t.Errorf("dry-run should say would-write, got:\n%s", stdout.String())
	}

	after, _ := os.ReadFile(regPath)
	if !bytes.Equal(before, after) {
		t.Error("dry-run modified the registry file")
	}
}

// TestRunSamples_WritesPopulated confirms a non-dry-run call rewrites the
// YAML so the previously-empty entry now carries the OpenAPI-derived
// sample, and the curated entry's sample is kept verbatim.
func TestRunSamples_WritesPopulated(t *testing.T) {
	tmp := t.TempDir()

	specPath := filepath.Join(tmp, "spec.yaml")
	if err := os.WriteFile(specPath, []byte(sampleSpec), 0o644); err != nil {
		t.Fatal(err)
	}
	regDir := filepath.Join(tmp, "registry")
	if err := os.MkdirAll(regDir, 0o755); err != nil {
		t.Fatal(err)
	}

	priorYAML := `entries:
  - category: serp
    subcommand: [google, organic, live]
    path: serp/google/organic/live/regular
    method: POST
    mode: live
    description: live serp
    response_sample: "CURATED"
  - category: labs
    subcommand: [google, keyword-overview, live]
    path: labs/keyword_overview/live
    method: POST
    mode: live
    description: labs overview
    response_sample: ""
`
	regPath := filepath.Join(regDir, "demo.yaml")
	if err := os.WriteFile(regPath, []byte(priorYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	var stdout bytes.Buffer
	if _, err := RunSamples(context.Background(), SamplesOptions{
		RegistryDir: regDir,
		Spec:        specPath,
		Stdout:      &stdout,
		Stderr:      &bytes.Buffer{},
	}); err != nil {
		t.Fatalf("RunSamples: %v", err)
	}

	out, err := os.ReadFile(regPath)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Entries []registry.Entry `yaml:"entries"`
	}
	if err := yaml.Unmarshal(out, &doc); err != nil {
		t.Fatalf("re-parse: %v\n---\n%s", err, out)
	}
	if len(doc.Entries) != 2 {
		t.Fatalf("entries lost: %d", len(doc.Entries))
	}
	var curated, populated *registry.Entry
	for i := range doc.Entries {
		switch doc.Entries[i].Path {
		case "serp/google/organic/live/regular":
			curated = &doc.Entries[i]
		case "labs/keyword_overview/live":
			populated = &doc.Entries[i]
		}
	}
	if curated == nil || populated == nil {
		t.Fatalf("entries not found: curated=%v populated=%v", curated, populated)
	}
	if curated.ResponseSample != "CURATED" {
		t.Errorf("curated entry was clobbered: %q", curated.ResponseSample)
	}
	if populated.ResponseSample == "" {
		t.Error("populated entry should have a sample")
	}
	if !strings.Contains(populated.ResponseSample, "status_code") {
		t.Errorf("populated sample missing structure: %q", populated.ResponseSample)
	}
}

// TestRunSamples_NoSourceLeavesUntouched asserts that when the spec has no
// matching path AND no sandbox fetcher fires, the entry's empty sample
// stays empty (Untouched stat increments).
func TestRunSamples_NoSourceLeavesUntouched(t *testing.T) {
	tmp := t.TempDir()
	specPath := filepath.Join(tmp, "spec.yaml")
	if err := os.WriteFile(specPath, []byte(sampleSpec), 0o644); err != nil {
		t.Fatal(err)
	}
	regDir := filepath.Join(tmp, "registry")
	if err := os.MkdirAll(regDir, 0o755); err != nil {
		t.Fatal(err)
	}

	priorYAML := `entries:
  - category: orphan
    subcommand: [missing, endpoint]
    path: orphan/missing/endpoint
    method: POST
    mode: live
    description: not in spec
    response_sample: ""
`
	regPath := filepath.Join(regDir, "orphan.yaml")
	if err := os.WriteFile(regPath, []byte(priorYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(regPath)

	stats, err := RunSamples(context.Background(), SamplesOptions{
		RegistryDir: regDir,
		Spec:        specPath,
		Stdout:      &bytes.Buffer{},
		Stderr:      &bytes.Buffer{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if stats.Untouched != 1 {
		t.Errorf("Untouched = %d, want 1", stats.Untouched)
	}
	after, _ := os.ReadFile(regPath)
	if !bytes.Equal(before, after) {
		t.Error("orphan entry's file was rewritten despite no changes")
	}
}

// TestRunSamples_SandboxFetcherWins asserts the sandbox path takes priority
// over the OpenAPI fallback when both succeed. Production leaves Sandbox
// off; the test exercises the wired-but-inert pathway via an injected
// fetcher.
func TestRunSamples_SandboxFetcherWins(t *testing.T) {
	tmp := t.TempDir()
	specPath := filepath.Join(tmp, "spec.yaml")
	if err := os.WriteFile(specPath, []byte(sampleSpec), 0o644); err != nil {
		t.Fatal(err)
	}
	regDir := filepath.Join(tmp, "registry")
	if err := os.MkdirAll(regDir, 0o755); err != nil {
		t.Fatal(err)
	}
	priorYAML := `entries:
  - category: serp
    subcommand: [google, organic, live]
    path: serp/google/organic/live/regular
    method: POST
    mode: live
    description: live serp
    response_sample: ""
`
	regPath := filepath.Join(regDir, "demo.yaml")
	if err := os.WriteFile(regPath, []byte(priorYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	stats, err := RunSamples(context.Background(), SamplesOptions{
		RegistryDir: regDir,
		Spec:        specPath,
		Sandbox:     true,
		SandboxFetcher: func(_ context.Context, e registry.Entry) ([]byte, error) {
			return []byte(`{"status_code":20000,"tasks":[{"id":"sandbox-id"}]}`), nil
		},
		Stdout: &bytes.Buffer{},
		Stderr: &bytes.Buffer{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if stats.FromLive != 1 {
		t.Errorf("FromLive = %d, want 1", stats.FromLive)
	}
	if stats.FromSpec != 0 {
		t.Errorf("FromSpec = %d, want 0 (sandbox should win)", stats.FromSpec)
	}

	out, _ := os.ReadFile(regPath)
	if !strings.Contains(string(out), "sandbox-id") {
		t.Errorf("sandbox sample didn't make it into the file:\n%s", out)
	}
}
