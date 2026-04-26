package registry

import (
	"encoding/json"
	"strings"
	"testing"
)

// minSpecCoverage is the floor we hold the embedded registry to: it must
// register at least this many endpoints across every category. The number
// reflects ≥90% of the user-facing DataForSEO v3 endpoints at the time the
// generator was last run: the upstream OpenAPI spec exposes ~454 operations
// (less the 100 task_get/{id} pairings that share a command with their
// task_post counterpart, plus 17 path-parameterised endpoints we don't yet
// substitute), leaving 437 eligible commands. When the generator is re-run
// against a newer spec, this floor only ever grows.
const minSpecCoverage = 393 // 90% of 437

// curatedCategories enumerates categories whose every entry MUST satisfy the
// FR-032 contract (description + help_text + credit_cost + example +
// inline JSON response_sample). The MVP wave-2 hand-curated SERP, Labs, and
// Backlinks; the remaining 9 categories ship as generator-defaults in v0.5
// and graduate into this list as wave-3 polishes them.
var curatedCategories = map[string]bool{
	"serp":      false, // expanded by generator: only the 4 v0.4 entries are fully curated
	"labs":      false, // ditto
	"backlinks": false, // ditto
}

// curatedV04Paths lists the specific paths that were hand-curated during the
// v0.1/v0.4 waves. These keep their full FR-032 contract through any
// regeneration via the merge.go preservation logic. Drift here = regression.
var curatedV04Paths = map[string]bool{
	"serp/google/organic/live/regular":  true,
	"serp/bing/organic/live/regular":    true,
	"serp/youtube/organic/live/regular": true,
	"serp/google/organic/task_post":     true,

	"dataforseo_labs/google/keyword_overview/live": true,
	"dataforseo_labs/google/keyword_ideas/live":    true,
	"dataforseo_labs/google/keyword_suggestions/live": true,
	"dataforseo_labs/google/ranked_keywords/live":  true,
	"dataforseo_labs/google/competitors_domain/live": true,

	"backlinks/summary/live":              true,
	"backlinks/backlinks/live":            true,
	"backlinks/anchors/live":              true,
	"backlinks/referring_domains/live":    true,
	"backlinks/bulk_ranks/live":           true,
}

// TestEmbeddedYAML_Smoke is a defensive guard over the real embedded registry.
// It reflects the v0.5 reality where the generator emits ~454 entries across
// 12 categories: most ship with generator-derived structural fields and empty
// curated bodies (help_text/example/credit_cost/response_sample) for now.
//
// Strict guarantees (always):
//   - Load() succeeds.
//   - Total entry count ≥ minSpecCoverage (FR-004 / K4 floor).
//   - All 12 top-level categories present with ≥1 entry each.
//   - No duplicate Path across all categories.
//   - Every Entry has non-empty Description (the generator always derives one
//     from the spec summary/description).
//   - Every Entry's Flags have unique Name within the entry.
//   - Inline ResponseSample, when present, parses as valid JSON.
//
// Curated guarantees (subset):
//   - Every path in curatedV04Paths still satisfies the full FR-032 contract
//     (HelpText + CreditCost + Example + inline JSON ResponseSample). This
//     verifies that the generator's merge logic preserved curated fields.
func TestEmbeddedYAML_Smoke(t *testing.T) {
	reg, err := Load()
	if err != nil {
		t.Fatalf("Load embedded registry: %v", err)
	}
	if reg == nil || len(reg.Entries) == 0 {
		t.Fatal("embedded registry is empty")
	}

	if got := len(reg.Entries); got < minSpecCoverage {
		t.Errorf("entry count = %d, want at least %d (≥90%% of v3 spec)", got, minSpecCoverage)
	}

	wantCategories := []string{
		"serp", "labs", "backlinks",
		"ai-opt", "appendix", "keywords-data",
		"onpage", "domain-analytics", "content-analysis",
		"merchant", "app-data", "business-data",
	}

	seenPaths := make(map[string]string) // path -> subcommand join for error context
	categoryCounts := map[string]int{}

	for _, e := range reg.Entries {
		sub := strings.Join(e.Subcommand, " ")
		label := e.Category + " " + sub

		// Duplicate Path across the whole registry.
		if prev, dup := seenPaths[e.Path]; dup {
			t.Errorf("duplicate path %q: seen in %q and %q", e.Path, prev, label)
		}
		seenPaths[e.Path] = label
		categoryCounts[e.Category]++

		// Description always required (generator pulls it from spec).
		if strings.TrimSpace(e.Description) == "" {
			t.Errorf("[%s] missing Description", label)
		}

		// Inline ResponseSample, when set, must be valid JSON.
		sample := strings.TrimSpace(e.ResponseSample)
		if sample != "" {
			var v any
			if err := json.Unmarshal([]byte(sample), &v); err != nil {
				t.Errorf("[%s] ResponseSample is not valid JSON: %v", label, err)
			}
		}

		// Flag name uniqueness within the entry.
		flagSeen := map[string]struct{}{}
		for _, f := range e.Flags {
			if _, dup := flagSeen[f.Name]; dup {
				t.Errorf("[%s] duplicate flag name %q", label, f.Name)
			}
			flagSeen[f.Name] = struct{}{}
		}

		// Curated v0.1/v0.4 entries must keep their full FR-032 contract.
		if curatedV04Paths[e.Path] {
			if strings.TrimSpace(e.HelpText) == "" {
				t.Errorf("[%s] curated entry missing HelpText", label)
			}
			if strings.TrimSpace(e.CreditCost) == "" {
				t.Errorf("[%s] curated entry missing CreditCost", label)
			}
			if strings.TrimSpace(e.Example) == "" {
				t.Errorf("[%s] curated entry missing Example", label)
			}
			if strings.TrimSpace(e.ResponseSample) == "" {
				t.Errorf("[%s] curated entry missing inline ResponseSample", label)
			}
		}
	}

	for _, cat := range wantCategories {
		if categoryCounts[cat] == 0 {
			t.Errorf("category %q has no entries", cat)
		}
	}

	// Sanity check: at least 12 categories registered (FR-004 needs all 12
	// top-level categories surfaced in `dfseo --help`).
	if len(categoryCounts) < 12 {
		t.Errorf("category coverage = %d, want at least 12", len(categoryCounts))
	}
}
