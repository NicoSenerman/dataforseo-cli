package openapigen

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/KLIXPERT-io/dataforseo-cli/internal/registry"
	"gopkg.in/yaml.v3"
)

// limitRenameSpec is a tiny OpenAPI fixture that exercises the body-property
// rename rule for `limit`. It declares a single POST endpoint whose request
// body has top-level `limit`, `offset`, and `keyword` properties so we can
// assert: (a) `limit` becomes `--page-size` with body_key `limit`, (b)
// `offset` is unaffected, (c) other unrelated body fields are unaffected.
const limitRenameSpec = `
openapi: 3.0.1
info:
  title: Limit Rename Test Spec
  version: '0.1'
paths:
  /v3/labs/google/keyword_ideas/live:
    post:
      tags: [DataforseoLabs]
      operationId: GoogleKeywordIdeasLive
      summary: Live Google keyword ideas
      requestBody:
        content:
          application/json:
            schema:
              type: array
              items:
                $ref: '#/components/schemas/KeywordIdeasRequest'
components:
  schemas:
    KeywordIdeasRequest:
      type: object
      required: [keywords]
      properties:
        keywords:
          type: array
          items:
            type: string
          description: Search seeds.
        location_code:
          type: integer
          description: DataForSEO location code.
        limit:
          type: integer
          default: 100
          description: Page size — max 1000 per call.
        offset:
          type: integer
          default: 0
          description: Result offset within the paginated set.
`

// TestDeriveBodyFlagsRenamesLimit verifies that a body-level `limit` property
// is emitted as a `--page-size` flag with `body_key: limit`, while sibling
// properties (`offset`, `keywords`, `location_code`) come through unchanged.
func TestDeriveBodyFlagsRenamesLimit(t *testing.T) {
	tmp := t.TempDir()
	specPath := filepath.Join(tmp, "spec.yaml")
	if err := os.WriteFile(specPath, []byte(limitRenameSpec), 0o644); err != nil {
		t.Fatal(err)
	}
	outDir := filepath.Join(tmp, "registry")
	if err := os.MkdirAll(outDir, 0o755); err != nil {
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

	// Find the generated YAML file (category routing decides the filename).
	matches, err := filepath.Glob(filepath.Join(outDir, "*.yaml"))
	if err != nil || len(matches) == 0 {
		t.Fatalf("no generated yaml files: %v %v", err, matches)
	}

	var entry *registry.Entry
	for _, m := range matches {
		data, err := os.ReadFile(m)
		if err != nil {
			t.Fatal(err)
		}
		var doc struct {
			Entries []registry.Entry `yaml:"entries"`
		}
		if err := yaml.Unmarshal(data, &doc); err != nil {
			t.Fatalf("parse %s: %v", m, err)
		}
		for i := range doc.Entries {
			if doc.Entries[i].Path == "labs/google/keyword_ideas/live" {
				entry = &doc.Entries[i]
				break
			}
		}
		if entry != nil {
			break
		}
	}
	if entry == nil {
		t.Fatalf("expected entry for labs/google/keyword_ideas/live not found in %v", matches)
	}

	// Index flags by name for ergonomic assertions.
	byName := make(map[string]registry.Flag, len(entry.Flags))
	for _, f := range entry.Flags {
		byName[f.Name] = f
	}

	// 1. The body `limit` property must surface as `--page-size`.
	pageSize, ok := byName["page-size"]
	if !ok {
		t.Fatalf("expected --page-size flag derived from body `limit`, got flags: %v", flagNames(entry.Flags))
	}
	if pageSize.BodyKey != "limit" {
		t.Errorf("page-size body_key = %q, want %q (wire key must stay `limit`)", pageSize.BodyKey, "limit")
	}
	if pageSize.Type != "int" {
		t.Errorf("page-size type = %q, want int", pageSize.Type)
	}

	// 2. There must be NO `--limit` flag emitted on this leaf command.
	if _, exists := byName["limit"]; exists {
		t.Errorf("body `limit` should have been renamed; --limit flag still present: %v", flagNames(entry.Flags))
	}

	// 3. `offset` must be unaffected — same name, no spurious body_key
	// override (spec name == kebab name, so body_key should be empty).
	offset, ok := byName["offset"]
	if !ok {
		t.Fatalf("expected --offset flag, got flags: %v", flagNames(entry.Flags))
	}
	if offset.BodyKey != "" {
		t.Errorf("offset body_key = %q, want empty (no rename needed)", offset.BodyKey)
	}
	if offset.Type != "int" {
		t.Errorf("offset type = %q, want int", offset.Type)
	}

	// 4. Non-`limit` properties survive the rename rule untouched. The
	// kebab rule still applies (location_code → location-code with body_key
	// = location_code).
	loc, ok := byName["location-code"]
	if !ok {
		t.Fatalf("expected --location-code flag, got flags: %v", flagNames(entry.Flags))
	}
	if loc.BodyKey != "location_code" {
		t.Errorf("location-code body_key = %q, want location_code", loc.BodyKey)
	}

	// 5. Required-flag detection still works for sibling properties.
	kw, ok := byName["keywords"]
	if !ok {
		t.Fatalf("expected --keywords flag, got flags: %v", flagNames(entry.Flags))
	}
	if !kw.Required {
		t.Errorf("keywords flag should be required")
	}
}

func flagNames(flags []registry.Flag) []string {
	out := make([]string, 0, len(flags))
	for _, f := range flags {
		out = append(out, f.Name)
	}
	return out
}
