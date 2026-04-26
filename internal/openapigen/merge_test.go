package openapigen

import (
	"testing"
	"time"

	"github.com/KLIXPERT-io/dataforseo-cli/internal/registry"
)

// TestMergePreservesCuratedFields verifies the central FR-003 contract: when
// a curated entry already exists, regeneration must not clobber its
// help_text, credit_cost, example, default_fields, defaults, response_sample,
// response_sample_ref, ttl_override, description, subcommand, or category.
func TestMergePreservesCuratedFields(t *testing.T) {
	prior := registry.Entry{
		Category:          "labs",
		Subcommand:        []string{"google", "keyword-overview", "live"},
		Path:              "dataforseo_labs/google/keyword_overview/live",
		Method:            "POST",
		Mode:              "live",
		Description:       "Curated description that should win",
		HelpText:          "long curated help",
		CreditCost:        "$0.01 per call (curated)",
		Example:           "dfseo labs google keyword-overview live --keywords pizza",
		DefaultFields:     []string{"keyword", "search_volume", "cpc"},
		Defaults:          map[string]any{"language_code": "en", "location_code": 2840},
		ResponseSample:    "{ inline curated sample }",
		ResponseSampleRef: "samples/keyword_overview.json",
		TTLOverride:       7 * 24 * time.Hour,
	}

	generated := registry.Entry{
		Category:    "labs",
		Subcommand:  []string{"google", "keyword_overview", "live"}, // would-be spec form
		Path:        "dataforseo_labs/google/keyword_overview/live",
		Method:      "POST",
		Mode:        "live",
		Description: "Spec-derived description",
		// Notice: no curated fields populated in generated.
		HelpText:      "",
		CreditCost:    "",
		Example:       "",
		DefaultFields: nil,
		Defaults:      nil,
		Flags: []registry.Flag{
			{Name: "keywords", Type: "stringSlice", Required: true, Help: "spec help"},
			{Name: "location-code", Type: "int", BodyKey: "location_code", Help: "spec help"},
		},
	}

	got := Merge(prior, generated)

	if got.HelpText != prior.HelpText {
		t.Errorf("HelpText clobbered: got %q want %q", got.HelpText, prior.HelpText)
	}
	if got.CreditCost != prior.CreditCost {
		t.Errorf("CreditCost clobbered: got %q want %q", got.CreditCost, prior.CreditCost)
	}
	if got.Example != prior.Example {
		t.Errorf("Example clobbered: got %q", got.Example)
	}
	if got.ResponseSample != prior.ResponseSample {
		t.Errorf("ResponseSample clobbered: got %q", got.ResponseSample)
	}
	if got.ResponseSampleRef != prior.ResponseSampleRef {
		t.Errorf("ResponseSampleRef clobbered: got %q", got.ResponseSampleRef)
	}
	if got.TTLOverride != prior.TTLOverride {
		t.Errorf("TTLOverride clobbered: got %v", got.TTLOverride)
	}
	if got.Description != prior.Description {
		t.Errorf("Description not preserved: got %q want %q", got.Description, prior.Description)
	}
	if len(got.DefaultFields) != 3 || got.DefaultFields[0] != "keyword" {
		t.Errorf("DefaultFields lost: %v", got.DefaultFields)
	}
	if got.Defaults["location_code"] != 2840 {
		t.Errorf("Defaults map lost: %v", got.Defaults)
	}
	// Subcommand from prior (kebab) wins over spec's snake_case form.
	if len(got.Subcommand) != 3 || got.Subcommand[1] != "keyword-overview" {
		t.Errorf("Subcommand not preserved: %v", got.Subcommand)
	}
}

// TestMergeAdoptsSpecStructuralFields verifies generated structural fields
// (path, method, flags, mode, task_get_path) propagate when they change in
// the spec. Curators don't get to override the wire shape.
func TestMergeAdoptsSpecStructuralFields(t *testing.T) {
	prior := registry.Entry{
		Path:        "serp/google/organic/task_post",
		Method:      "POST",
		Mode:        "task",
		TaskGetPath: "serp/google/organic/task_get/regular", // outdated
		Flags: []registry.Flag{
			{Name: "keyword", Type: "string", Required: true, Help: "curator help", Short: "k"},
		},
	}
	generated := registry.Entry{
		Path:        "serp/google/organic/task_post",
		Method:      "POST",
		Mode:        "task",
		TaskGetPath: "serp/google/organic/task_get/advanced", // updated
		Flags: []registry.Flag{
			{Name: "keyword", Type: "string", Required: true, Help: "spec help"},
			{Name: "location_code", Type: "int", BodyKey: "location_code", Help: "spec help"},
		},
	}

	got := Merge(prior, generated)

	if got.TaskGetPath != "serp/google/organic/task_get/advanced" {
		t.Errorf("task_get_path not updated from spec: %q", got.TaskGetPath)
	}
	if len(got.Flags) != 2 {
		t.Fatalf("expected 2 flags after merge, got %d (%v)", len(got.Flags), got.Flags)
	}
	// First flag should be `keyword` (prior order preserved), with curator
	// short shorthand AND help_text retained.
	if got.Flags[0].Name != "keyword" {
		t.Errorf("expected first flag keyword, got %q", got.Flags[0].Name)
	}
	if got.Flags[0].Short != "k" {
		t.Errorf("flag short shorthand lost: %q", got.Flags[0].Short)
	}
	if got.Flags[0].Help != "curator help" {
		t.Errorf("flag help not preserved: %q", got.Flags[0].Help)
	}
}

// TestMergeFlagsDropRemovedFromSpec verifies that flags removed from the
// upstream spec are dropped from the merged registry — the spec is the source
// of truth for the wire shape.
func TestMergeFlagsDropRemovedFromSpec(t *testing.T) {
	prior := registry.Entry{
		Flags: []registry.Flag{
			{Name: "keyword", Type: "string", Help: "curator help for keyword"},
			{Name: "obsolete", Type: "string", Help: "curator help for obsolete"},
		},
	}
	generated := registry.Entry{
		Flags: []registry.Flag{
			{Name: "keyword", Type: "string", Help: "spec help"},
			// `obsolete` is gone from the spec.
		},
	}
	got := Merge(prior, generated)
	if len(got.Flags) != 1 {
		t.Fatalf("expected 1 flag after dropping obsolete, got %d (%v)", len(got.Flags), got.Flags)
	}
	if got.Flags[0].Name != "keyword" {
		t.Errorf("unexpected flag survived: %q", got.Flags[0].Name)
	}
	if got.Flags[0].Help != "curator help for keyword" {
		t.Errorf("curator help lost: %q", got.Flags[0].Help)
	}
}

// TestMergeFlagsAppendNewFromSpec verifies that flags new in the spec are
// appended to the prior order.
func TestMergeFlagsAppendNewFromSpec(t *testing.T) {
	prior := registry.Entry{
		Flags: []registry.Flag{
			{Name: "keyword", Type: "string", Help: "curator"},
		},
	}
	generated := registry.Entry{
		Flags: []registry.Flag{
			{Name: "keyword", Type: "string", Help: "spec"},
			{Name: "depth", Type: "int", Help: "spec depth"},
		},
	}
	got := Merge(prior, generated)
	if len(got.Flags) != 2 || got.Flags[0].Name != "keyword" || got.Flags[1].Name != "depth" {
		t.Fatalf("unexpected flag order/contents: %+v", got.Flags)
	}
	if got.Flags[1].Help != "spec depth" {
		t.Errorf("new flag help not from spec: %q", got.Flags[1].Help)
	}
}

// TestMergeRequiredFollowsSpec verifies the safety check: if the spec marks a
// flag required, that wins regardless of the prior value, so the CLI can't
// generate calls that 400 server-side.
func TestMergeRequiredFollowsSpec(t *testing.T) {
	prior := registry.Entry{
		Flags: []registry.Flag{
			{Name: "keyword", Type: "string", Required: false, Help: "curator"},
		},
	}
	generated := registry.Entry{
		Flags: []registry.Flag{
			{Name: "keyword", Type: "string", Required: true, Help: "spec"},
		},
	}
	got := Merge(prior, generated)
	if !got.Flags[0].Required {
		t.Error("Required from spec should win, got false")
	}
}

// TestMergeIntoFilePreservesUnknownEntries verifies that an entry present in
// the prior file but absent from the generated set (e.g. the curator added a
// hand-rolled endpoint not yet in OpenAPI) survives the regeneration.
func TestMergeIntoFilePreservesUnknownEntries(t *testing.T) {
	prior := priorFile{
		Entries: []registry.Entry{
			{Path: "serp/google/organic/live/regular", Method: "POST", Mode: "live", HelpText: "A"},
			{Path: "serp/custom/handcrafted", Method: "POST", Mode: "live", HelpText: "B"},
		},
	}
	generated := []registry.Entry{
		{
			Path: "serp/google/organic/live/regular", Method: "POST", Mode: "live",
			Description: "spec",
			Flags:       []registry.Flag{{Name: "keyword", Type: "string", Required: true}},
		},
		// Note: serp/custom/handcrafted not in spec.
	}

	merged, stats := mergeIntoFile(prior, generated)
	if len(merged) != 2 {
		t.Fatalf("expected 2 entries, got %d", len(merged))
	}
	if stats.updated != 1 || stats.kept != 1 || stats.added != 0 {
		t.Errorf("unexpected stats: %+v", stats)
	}
	// The handcrafted entry should still have its curator help_text.
	if merged[1].Path != "serp/custom/handcrafted" || merged[1].HelpText != "B" {
		t.Errorf("handcrafted entry not preserved: %+v", merged[1])
	}
}

// TestMergeSiblingPathParamEntries verifies the sibling-pair merge: when both
// a bare and a `<bare>/{param}` entry exist for the same (category,
// subcommand, method), they collapse into one entry with the path-param
// marked optional and the parameterised path retained.
func TestMergeSiblingPathParamEntries(t *testing.T) {
	bare := registry.Entry{
		Category:    "serp",
		Subcommand:  []string{"google", "locations"},
		Path:        "serp/google/locations",
		Method:      "GET",
		Mode:        "live",
		Description: "Bare description (richer)",
	}
	param := registry.Entry{
		Category:    "serp",
		Subcommand:  []string{"google", "locations"},
		Path:        "serp/google/locations/{country}",
		Method:      "GET",
		Mode:        "live",
		Description: "param desc",
		PathParams: []registry.PathParam{
			{Name: "country", Required: true, Help: "ISO code"},
		},
	}

	got := mergeSiblingPathParamEntries([]registry.Entry{bare, param})
	if len(got) != 1 {
		t.Fatalf("want 1 entry after merge, got %d: %+v", len(got), got)
	}
	e := got[0]
	if e.Path != "serp/google/locations/{country}" {
		t.Errorf("Path = %q, want parameterised form", e.Path)
	}
	if len(e.PathParams) != 1 || e.PathParams[0].Required {
		t.Errorf("path_param should be forced optional: %+v", e.PathParams)
	}
}

// TestMergeSiblingPathParamEntries_NoMatch verifies that groups which DON'T
// fit the bare/param sibling shape (two bare, two param, or unrelated
// categories) are left alone.
func TestMergeSiblingPathParamEntries_NoMatch(t *testing.T) {
	a := registry.Entry{Category: "x", Subcommand: []string{"foo"}, Method: "GET", Path: "x/foo"}
	b := registry.Entry{Category: "x", Subcommand: []string{"foo"}, Method: "POST", Path: "x/foo"}
	got := mergeSiblingPathParamEntries([]registry.Entry{a, b})
	if len(got) != 2 {
		t.Errorf("different methods must not merge: %+v", got)
	}
}

// TestKeyOfNormalizesPaths ensures CuratedKey lookups match across formatting
// differences (leading /v3, trailing slash, case in method).
func TestKeyOfNormalizesPaths(t *testing.T) {
	cases := []struct {
		path, method string
		want         CuratedKey
	}{
		{"serp/google/organic/live/regular", "post", CuratedKey{"serp/google/organic/live/regular", "POST"}},
		{"/v3/serp/google/organic/live/regular", "POST", CuratedKey{"serp/google/organic/live/regular", "POST"}},
		{"/serp/google/organic/live/regular/", " get ", CuratedKey{"serp/google/organic/live/regular", "GET"}},
	}
	for _, c := range cases {
		got := KeyOf(c.path, c.method)
		if got != c.want {
			t.Errorf("KeyOf(%q,%q) = %+v, want %+v", c.path, c.method, got, c.want)
		}
	}
}
