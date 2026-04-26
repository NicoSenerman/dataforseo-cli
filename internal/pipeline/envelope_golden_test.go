package pipeline

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// loadFixture reads a committed testdata fixture by project-relative path.
// Uses ../../ to cross out of internal/pipeline → repo root.
func loadFixture(t *testing.T, rel string) []byte {
	t.Helper()
	full := filepath.Join("..", "..", rel)
	b, err := os.ReadFile(full)
	if err != nil {
		t.Fatalf("read fixture %s: %v", full, err)
	}
	return b
}

// TestEnvelopeStrip_GoldenFixture_DefaultStrips runs pipeline with default
// options against the committed SERP fixture and asserts:
//   - envelope keys (status_code/tasks) are removed at the top level;
//   - the item keys (title/url) flow through to the output;
//   - FR-014 non-list root is a no-op (single-task, single-result → a map).
func TestEnvelopeStrip_GoldenFixture_DefaultStrips(t *testing.T) {
	raw := loadFixture(t, "testdata/fixtures/serp/google_organic_live.json")

	out, err := Run(raw, Options{Format: "json", Limit: 10})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(out, &decoded); err != nil {
		t.Fatalf("output not a JSON object: %v\n%s", err, out)
	}

	// Envelope must be peeled: no "status_code" / "tasks" at top level.
	for _, k := range []string{"status_code", "tasks", "tasks_count", "status_message"} {
		if _, present := decoded[k]; present {
			t.Errorf("top-level envelope key %q leaked into stripped output", k)
		}
	}

	// Stripped shape is the single result object; items live inside.
	items, ok := decoded["items"].([]any)
	if !ok {
		t.Fatalf("items array missing; stripped shape was: %#v", decoded)
	}
	if len(items) == 0 {
		t.Fatal("items array unexpectedly empty")
	}
	first, ok := items[0].(map[string]any)
	if !ok {
		t.Fatalf("items[0] not a map: %T", items[0])
	}
	for _, k := range []string{"title", "url"} {
		if _, ok := first[k]; !ok {
			t.Errorf("items[0] missing %q key; got %v", k, first)
		}
	}
}

// TestEnvelopeStrip_GoldenFixture_RawKeepsEnvelope confirms --raw retains
// every envelope marker so the user can inspect task ids, cost, etc.
func TestEnvelopeStrip_GoldenFixture_RawKeepsEnvelope(t *testing.T) {
	raw := loadFixture(t, "testdata/fixtures/serp/google_organic_live.json")

	out, err := Run(raw, Options{Format: "json", Raw: true, Limit: 0})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	s := string(out)
	for _, want := range []string{`"status_code"`, `"tasks"`, `"tasks_count"`} {
		if !strings.Contains(s, want) {
			t.Errorf("--raw output missing envelope key %s", want)
		}
	}
}

// TestEnvelopeStrip_GoldenFixture_FilterProjection runs a combined JSONPath +
// object-projection filter against the fixture's stripped shape and asserts
// only title/url survive per row.
func TestEnvelopeStrip_GoldenFixture_FilterProjection(t *testing.T) {
	raw := loadFixture(t, "testdata/fixtures/serp/google_organic_live.json")

	out, err := Run(raw, Options{
		Format: "json",
		Filter: "items[*].{title,url}",
		Limit:  0,
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	var rows []map[string]any
	if err := json.Unmarshal(out, &rows); err != nil {
		t.Fatalf("output not a JSON list: %v\n%s", err, out)
	}
	if len(rows) == 0 {
		t.Fatal("no rows after projection")
	}
	for i, r := range rows {
		if _, ok := r["title"]; !ok {
			t.Errorf("row %d missing title: %v", i, r)
		}
		if _, ok := r["url"]; !ok {
			t.Errorf("row %d missing url: %v", i, r)
		}
		// Rows with no url (e.g. the people_also_ask block) legitimately have
		// nil url — projection keeps the key with value nil per pickKeys:
		// the nil-case is that the source map had `"url": null`, which still
		// round-trips. What must NOT appear are keys outside the projection.
		for k := range r {
			if k != "title" && k != "url" {
				t.Errorf("row %d leaked extra key %q: %v", i, k, r)
			}
		}
	}
}
