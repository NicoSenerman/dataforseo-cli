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

// miniSpec is a tiny but spec-shape-correct OpenAPI 3.0 fixture covering one
// SERP live endpoint, one SERP task_post endpoint, and the matching task_get
// retrieval URL. It exercises every code path the generator cares about
// (live mode, task mode w/ task_get_path resolution, body-property → flag
// mapping, $ref resolution, required-flag detection).
const miniSpec = `
openapi: 3.0.1
info:
  title: Mini Test Spec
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
                $ref: '#/components/schemas/SerpLiveRequest'
  /v3/serp/google/organic/task_post:
    post:
      tags: [Serp]
      operationId: GoogleOrganicTaskPost
      summary: Submit Google organic SERP task
      requestBody:
        content:
          application/json:
            schema:
              type: array
              items:
                $ref: '#/components/schemas/SerpLiveRequest'
  /v3/serp/google/organic/task_get/advanced/{id}:
    get:
      tags: [Serp]
      operationId: GoogleOrganicTaskGetAdvanced
      summary: Retrieve a previously submitted Google organic task
      parameters:
        - name: id
          in: path
          required: true
          schema:
            type: string
components:
  schemas:
    SerpLiveRequest:
      type: object
      required: [keyword]
      properties:
        keyword:
          type: string
          description: The search query.
        location_code:
          type: integer
          description: DataForSEO location code.
        language_code:
          type: string
          description: ISO language code.
        depth:
          type: integer
          default: 10
          description: Number of results.
        device:
          type: string
          enum: [desktop, mobile]
`

// TestRunFromFixture writes the mini spec to disk, runs the generator
// pointing at it, and asserts that the resulting registry/serp.yaml has the
// expected shape (entries, modes, task_get_path, flags).
func TestRunFromFixture(t *testing.T) {
	tmp := t.TempDir()
	specPath := filepath.Join(tmp, "spec.yaml")
	if err := os.WriteFile(specPath, []byte(miniSpec), 0o644); err != nil {
		t.Fatal(err)
	}
	outDir := filepath.Join(tmp, "registry")
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	n, err := Run(context.Background(), Options{
		Spec:   specPath,
		OutDir: outDir,
		Stdout: &stdout,
		Stderr: &stderr,
	})
	if err != nil {
		t.Fatalf("Run: %v\nstdout=%s\nstderr=%s", err, stdout.String(), stderr.String())
	}
	if n != 2 {
		t.Errorf("expected 2 operations extracted, got %d", n)
	}

	// Verify the generated file parses back into Entries and has the shape
	// we expect.
	data, err := os.ReadFile(filepath.Join(outDir, "serp.yaml"))
	if err != nil {
		t.Fatalf("read generated serp.yaml: %v", err)
	}
	var doc struct {
		Entries []registry.Entry `yaml:"entries"`
	}
	if err := yaml.Unmarshal(data, &doc); err != nil {
		t.Fatalf("re-parse generated yaml: %v\n---\n%s", err, data)
	}
	if len(doc.Entries) != 2 {
		t.Fatalf("expected 2 entries in serp.yaml, got %d:\n%s", len(doc.Entries), data)
	}

	// Find each entry by path and assert its key fields.
	var live, task *registry.Entry
	for i := range doc.Entries {
		switch doc.Entries[i].Path {
		case "serp/google/organic/live/regular":
			live = &doc.Entries[i]
		case "serp/google/organic/task_post":
			task = &doc.Entries[i]
		}
	}
	if live == nil || task == nil {
		t.Fatalf("missing expected entries: live=%v task=%v", live, task)
	}

	if live.Mode != "live" {
		t.Errorf("live entry mode = %q, want live", live.Mode)
	}
	if live.Method != "POST" {
		t.Errorf("live entry method = %q, want POST", live.Method)
	}
	if live.Category != "serp" {
		t.Errorf("live entry category = %q, want serp", live.Category)
	}
	// Flags should include `keyword` (required) and `location-code` (kebab).
	if !hasRequiredFlag(live.Flags, "keyword") {
		t.Errorf("live missing required keyword flag: %+v", live.Flags)
	}
	if !hasFlag(live.Flags, "location-code") {
		t.Errorf("live missing location-code flag: %+v", live.Flags)
	}
	// Make sure the body_key for kebab-renamed flags was emitted.
	for _, f := range live.Flags {
		if f.Name == "location-code" && f.BodyKey != "location_code" {
			t.Errorf("location-code body_key = %q, want location_code", f.BodyKey)
		}
	}

	if task.Mode != "task" {
		t.Errorf("task entry mode = %q, want task", task.Mode)
	}
	if task.TaskGetPath != "serp/google/organic/task_get/advanced" {
		t.Errorf("task_get_path = %q", task.TaskGetPath)
	}
	if !containsString(task.Subcommand, "task") {
		t.Errorf("task subcommand should include 'task': %v", task.Subcommand)
	}
}

// TestRunPreservesCuratedFile is the end-to-end FR-003 acceptance test:
// pre-seed a curated registry/serp.yaml with HelpText etc., run the
// generator over a spec for the same endpoint, and verify the curated
// fields survive in the rewritten file.
func TestRunPreservesCuratedFile(t *testing.T) {
	tmp := t.TempDir()
	specPath := filepath.Join(tmp, "spec.yaml")
	if err := os.WriteFile(specPath, []byte(miniSpec), 0o644); err != nil {
		t.Fatal(err)
	}
	outDir := filepath.Join(tmp, "registry")
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		t.Fatal(err)
	}

	priorYAML := `# Curated header banner — must be preserved verbatim.
#
# Multi-line comment block describing the file.
entries:
  - category: serp
    subcommand: [google, organic, live]
    path: serp/google/organic/live/regular
    method: POST
    mode: live
    description: Curator description
    help_text: |
      Curated multi-line help text
      that the generator must not clobber.
    credit_cost: "$0.002 per task — confirm in plan"
    example: dfseo serp google organic live --keyword pizza
    response_sample_ref: samples/serp_live.json
    default_fields: [rank_group, title, url]
    defaults:
      location_code: 2840
      language_code: en
    flags:
      - { name: keyword, short: k, type: string, required: true, help: Curated keyword help }
`
	if err := os.WriteFile(filepath.Join(outDir, "serp.yaml"), []byte(priorYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := Run(context.Background(), Options{
		Spec:   specPath,
		OutDir: outDir,
		Stdout: &bytes.Buffer{},
		Stderr: &bytes.Buffer{},
	}); err != nil {
		t.Fatalf("Run: %v", err)
	}

	out, err := os.ReadFile(filepath.Join(outDir, "serp.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	body := string(out)

	// Header comment block must survive.
	if !strings.Contains(body, "Curated header banner") {
		t.Errorf("header comment lost:\n%s", body)
	}
	if !strings.Contains(body, "Curated multi-line help text") {
		t.Errorf("help_text not preserved:\n%s", body)
	}
	if !strings.Contains(body, "$0.002 per task") {
		t.Errorf("credit_cost lost:\n%s", body)
	}
	if !strings.Contains(body, "samples/serp_live.json") {
		t.Errorf("response_sample_ref lost:\n%s", body)
	}
	if !strings.Contains(body, "rank_group") {
		t.Errorf("default_fields lost:\n%s", body)
	}

	// Re-parse and verify the curator's `short: k` survived on the keyword flag.
	var doc struct {
		Entries []registry.Entry `yaml:"entries"`
	}
	if err := yaml.Unmarshal(out, &doc); err != nil {
		t.Fatalf("re-parse: %v", err)
	}
	var kw *registry.Flag
	for _, e := range doc.Entries {
		if e.Path != "serp/google/organic/live/regular" {
			continue
		}
		for i := range e.Flags {
			if e.Flags[i].Name == "keyword" {
				kw = &e.Flags[i]
			}
		}
	}
	if kw == nil {
		t.Fatal("keyword flag missing from regenerated file")
	}
	if kw.Short != "k" {
		t.Errorf("flag short shorthand lost: %q", kw.Short)
	}
	if !strings.Contains(kw.Help, "Curated keyword help") {
		t.Errorf("flag help lost: %q", kw.Help)
	}
}

// TestRunDryRunWritesNothing verifies --dry-run preserves disk state.
func TestRunDryRunWritesNothing(t *testing.T) {
	tmp := t.TempDir()
	specPath := filepath.Join(tmp, "spec.yaml")
	if err := os.WriteFile(specPath, []byte(miniSpec), 0o644); err != nil {
		t.Fatal(err)
	}
	outDir := filepath.Join(tmp, "registry")
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		t.Fatal(err)
	}

	var stdout bytes.Buffer
	if _, err := Run(context.Background(), Options{
		Spec:   specPath,
		OutDir: outDir,
		DryRun: true,
		Stdout: &stdout,
	}); err != nil {
		t.Fatalf("Run: %v", err)
	}

	if !strings.Contains(stdout.String(), "DRY RUN") {
		t.Errorf("expected DRY RUN marker in stdout, got: %s", stdout.String())
	}

	if _, err := os.Stat(filepath.Join(outDir, "serp.yaml")); !os.IsNotExist(err) {
		t.Errorf("expected serp.yaml to NOT exist in dry-run, stat err = %v", err)
	}
}

// TestExtractEntries_PathParamSibling covers the FR (path-param support)
// generator pass: when the spec exposes both a bare endpoint and a
// `<bare>/{param}` sibling for the same method, extractEntries collapses them
// into ONE entry whose Path keeps the placeholder, whose PathParams declare
// the parameter, and whose path-param is forced to optional (since the bare
// variant proves the call works without it).
func TestExtractEntries_PathParamSibling(t *testing.T) {
	const spec = `
openapi: 3.0.1
info:
  title: t
  version: '0.1'
paths:
  /v3/serp/google/locations:
    get:
      tags: [Serp]
      operationId: GoogleLocations
      summary: Locations list
  /v3/serp/google/locations/{country}:
    get:
      tags: [Serp]
      operationId: GoogleLocationsCountry
      summary: Locations by country
      parameters:
        - name: country
          in: path
          required: true
          description: ISO code
          schema:
            type: string
`
	doc, err := parseSpec([]byte(spec))
	if err != nil {
		t.Fatalf("parseSpec: %v", err)
	}
	got := extractEntries(doc)

	// Expect one entry, not two — the sibling pair collapsed.
	if len(got) != 1 {
		t.Fatalf("extractEntries returned %d entries, want 1: %+v", len(got), got)
	}
	e := got[0]
	if e.Path != "serp/google/locations/{country}" {
		t.Errorf("merged Path = %q, want serp/google/locations/{country}", e.Path)
	}
	if len(e.PathParams) != 1 {
		t.Fatalf("merged entry has %d path_params, want 1: %+v", len(e.PathParams), e.PathParams)
	}
	if e.PathParams[0].Name != "country" {
		t.Errorf("path_param name = %q, want country", e.PathParams[0].Name)
	}
	// Forced optional even though the spec marked it required: the bare
	// sibling proved the call works without the param.
	if e.PathParams[0].Required {
		t.Errorf("path_param should be forced optional after sibling merge: %+v", e.PathParams[0])
	}
}

// TestExtractEntries_PathParamOnly covers the case where the spec exposes
// ONLY the parameterised form (no bare sibling). The entry must keep its
// path-param and inherit Required from the spec — no auto-optional flip.
func TestExtractEntries_PathParamOnly(t *testing.T) {
	const spec = `
openapi: 3.0.1
info:
  title: t
  version: '0.1'
paths:
  /v3/merchant/amazon/products/{shop_ad_aclk}:
    get:
      tags: [Merchant]
      operationId: MerchantAmazonProductsShop
      summary: products by shop
      parameters:
        - name: shop_ad_aclk
          in: path
          required: true
          description: aclk
          schema:
            type: string
`
	doc, err := parseSpec([]byte(spec))
	if err != nil {
		t.Fatalf("parseSpec: %v", err)
	}
	got := extractEntries(doc)
	if len(got) != 1 {
		t.Fatalf("want 1 entry, got %d: %+v", len(got), got)
	}
	e := got[0]
	// Path must keep the placeholder; the placeholder is rewritten to the
	// kebab-cased name so synthesizer substitution by flag-name works.
	if !strings.Contains(e.Path, "{shop-ad-aclk}") {
		t.Errorf("expected kebab-cased placeholder in Path, got %q", e.Path)
	}
	if len(e.PathParams) != 1 || e.PathParams[0].Name != "shop-ad-aclk" {
		t.Fatalf("path_param wrong: %+v", e.PathParams)
	}
	if !e.PathParams[0].Required {
		t.Errorf("required should follow spec when no bare sibling: %+v", e.PathParams[0])
	}
}

func hasFlag(flags []registry.Flag, name string) bool {
	for _, f := range flags {
		if f.Name == name {
			return true
		}
	}
	return false
}

func hasRequiredFlag(flags []registry.Flag, name string) bool {
	for _, f := range flags {
		if f.Name == name && f.Required {
			return true
		}
	}
	return false
}

func containsString(ss []string, want string) bool {
	for _, s := range ss {
		if s == want {
			return true
		}
	}
	return false
}
