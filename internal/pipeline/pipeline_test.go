package pipeline

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/KLIXPERT-io/dataforseo-cli/internal/errs"
)

// helper to marshal any Go value to JSON for feeding into Run.
func toJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// --- Envelope strip -----------------------------------------------------

func TestEnvelopeStrip_SingleTaskSingleResult(t *testing.T) {
	env := map[string]any{
		"status_code":    float64(20000),
		"status_message": "Ok.",
		"tasks_count":    float64(1),
		"tasks": []any{map[string]any{
			"result": []any{map[string]any{"hello": "world"}},
		}},
	}
	out, err := Run(toJSON(t, env), Options{Format: "json", Limit: 0})
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, out)
	}
	if got["hello"] != "world" {
		t.Fatalf("expected stripped to single result, got %v", got)
	}
}

func TestEnvelopeStrip_MultiTaskConcat(t *testing.T) {
	env := map[string]any{
		"tasks_count": float64(2),
		"tasks": []any{
			map[string]any{"result": []any{map[string]any{"n": 1.0}, map[string]any{"n": 2.0}}},
			map[string]any{"result": []any{map[string]any{"n": 3.0}}},
		},
	}
	out, err := Run(toJSON(t, env), Options{Format: "json", Limit: 0})
	if err != nil {
		t.Fatal(err)
	}
	var got []map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, out)
	}
	if len(got) != 3 {
		t.Fatalf("expected concatenation of 3 results, got %d", len(got))
	}
}

func TestEnvelopeStrip_EmptyResult_FallsBackToTask(t *testing.T) {
	env := map[string]any{
		"tasks_count": float64(1),
		"tasks": []any{map[string]any{
			"id":     "abc",
			"result": []any{},
		}},
	}
	out, err := Run(toJSON(t, env), Options{Format: "json", Limit: 0})
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if got["id"] != "abc" {
		t.Fatalf("expected task[0] fallback, got %v", got)
	}
}

func TestEnvelopeStrip_NonEnvelope_NoOp(t *testing.T) {
	// A plain map with no envelope markers must pass through unchanged.
	v := map[string]any{"foo": "bar"}
	out, err := Run(toJSON(t, v), Options{Format: "json", Limit: 0})
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if got["foo"] != "bar" {
		t.Fatalf("expected passthrough, got %v", got)
	}
}

func TestEnvelopeStrip_Raw_DoesNotStrip(t *testing.T) {
	env := map[string]any{
		"status_code":    float64(20000),
		"status_message": "Ok.",
		"tasks":          []any{map[string]any{"result": []any{map[string]any{"x": 1.0}}}},
	}
	out, err := Run(toJSON(t, env), Options{Format: "json", Raw: true, Limit: 0})
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if _, ok := got["tasks"]; !ok {
		t.Fatalf("expected full envelope with tasks, got %v", got)
	}
}

// --- Filter -------------------------------------------------------------

func TestFilter_SimplePath(t *testing.T) {
	env := map[string]any{
		"tasks": []any{map[string]any{
			"result": []any{map[string]any{"items": []any{map[string]any{"title": "t1"}}}},
		}},
	}
	// Raw=true so envelope isn't pre-stripped; filter drills from the top.
	out, err := Run(toJSON(t, env), Options{
		Format: "json", Raw: true, Limit: 0,
		Filter: "tasks[0].result[0]",
	})
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, out)
	}
	if _, ok := got["items"]; !ok {
		t.Fatalf("expected items key, got %v", got)
	}
}

func TestFilter_Wildcard(t *testing.T) {
	v := map[string]any{"items": []any{
		map[string]any{"title": "a"},
		map[string]any{"title": "b"},
	}}
	out, err := Run(toJSON(t, v), Options{
		Format: "json", Limit: 0,
		Filter: "items[*].title",
	})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, out)
	}
	if len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Fatalf("expected [a b], got %v", got)
	}
}

func TestFilter_ObjectProjection(t *testing.T) {
	v := map[string]any{"items": []any{
		map[string]any{"title": "a", "url": "u1", "extra": 1.0},
		map[string]any{"title": "b", "url": "u2", "extra": 2.0},
	}}
	out, err := Run(toJSON(t, v), Options{
		Format: "json", Limit: 0,
		Filter: "items[*].{title,url}",
	})
	if err != nil {
		t.Fatal(err)
	}
	var got []map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, out)
	}
	if len(got) != 2 {
		t.Fatalf("expected 2 projected rows, got %d", len(got))
	}
	for _, row := range got {
		if _, ok := row["extra"]; ok {
			t.Fatalf("extra should have been dropped, got %v", row)
		}
		if _, ok := row["title"]; !ok {
			t.Fatalf("title missing in %v", row)
		}
		if _, ok := row["url"]; !ok {
			t.Fatalf("url missing in %v", row)
		}
	}
}

func TestFilter_BadPath(t *testing.T) {
	v := map[string]any{"x": 1}
	_, err := Run(toJSON(t, v), Options{Format: "json", Filter: "[???"})
	if err == nil {
		t.Fatal("expected error for invalid path")
	}
	e, ok := errs.AsDfseoError(err)
	if !ok {
		t.Fatalf("expected *errs.Error, got %T", err)
	}
	if e.Kind != errs.KindFilter {
		t.Fatalf("expected KindFilter, got %v", e.Kind)
	}
}

func TestFilter_PerlRegex(t *testing.T) {
	v := []any{
		map[string]any{"name": "Tyrol,Austria", "code": 20048.0},
		map[string]any{"name": "Vienna,Austria", "code": 20050.0},
		map[string]any{"name": "Innsbruck,Tyrol,Austria", "code": 1000941.0},
	}
	out, err := Run(toJSON(t, v), Options{
		Format: "json", Limit: 0,
		Filter: `$[?(@.name=~/tyrol/i)].{code,name}`,
	})
	if err != nil {
		t.Fatalf("expected Perl-style regex to be rewritten, got error: %v", err)
	}
	var got []map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, out)
	}
	if len(got) != 2 {
		t.Fatalf("expected 2 Tyrol matches, got %d: %v", len(got), got)
	}
}

func TestFilter_AutoTargetsEnvelope(t *testing.T) {
	// Full envelope — same shape DataForSEO returns. Without --raw the pipeline
	// would normally strip this to a bare result list, breaking the user's
	// `tasks[0].result[...]` path. The auto-target behavior should detect that
	// and skip the strip.
	env := map[string]any{
		"status_code":    float64(20000),
		"status_message": "Ok.",
		"tasks_count":    float64(1),
		"tasks": []any{map[string]any{
			"result": []any{
				map[string]any{"location_name": "Tyrol,Austria", "location_code": 20048.0},
				map[string]any{"location_name": "Vienna,Austria", "location_code": 20050.0},
			},
		}},
	}
	out, err := Run(toJSON(t, env), Options{
		Format: "json", Limit: 0,
		Filter: `tasks[0].result[?(@.location_name=~/tyrol/i)].{location_code,location_name}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	var got []map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, out)
	}
	if len(got) != 1 {
		t.Fatalf("expected 1 Tyrol match, got %d: %v", len(got), got)
	}
}

// TestFilter_ItemsAliasesListRoot covers the portability shim: endpoints
// like serp/google/locations strip to a flat list, but the canonical filter
// shape across the CLI is `items[*]...`. The shim wraps a list root in
// {items: list} when the filter starts with `items`, so the same path works
// uniformly whether the post-strip root is an object-with-items or a bare list.
func TestFilter_ItemsAliasesListRoot(t *testing.T) {
	// Envelope mirrors the serp/google/locations response shape: single task,
	// many results → strip yields a flat []any.
	env := map[string]any{
		"status_code":    float64(20000),
		"status_message": "Ok.",
		"tasks_count":    float64(1),
		"tasks": []any{map[string]any{
			"result": []any{
				map[string]any{"location_name": "Mayrhofen,Tyrol,Austria", "location_code": 9210491.0},
				map[string]any{"location_name": "Vienna,Austria", "location_code": 20050.0},
				map[string]any{"location_name": "Innsbruck,Tyrol,Austria", "location_code": 1000941.0},
			},
		}},
	}
	out, err := Run(toJSON(t, env), Options{
		Format: "json", Limit: 0,
		Filter: `items[?(@.location_name=~/tyrol/i)].{location_code,location_name}`,
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	var got []map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, out)
	}
	if len(got) != 2 {
		t.Fatalf("expected 2 Tyrol matches via items alias, got %d: %v", len(got), got)
	}
}

func TestPathStartsWithItems(t *testing.T) {
	cases := []struct {
		in   string
		want bool
	}{
		{`items`, true},
		{`items[*]`, true},
		{`items[?(@.x==1)]`, true},
		{`items.foo`, true},
		{`$.items[*]`, true},
		{`.items`, true},
		{`itemsX`, false},
		{`items_count`, false},
		{`result[*]`, false},
		{`[?(@.x==1)]`, false},
		{``, false},
	}
	for _, c := range cases {
		if got := pathStartsWithItems(c.in); got != c.want {
			t.Errorf("pathStartsWithItems(%q) = %v, want %v", c.in, got, c.want)
		}
	}
}

func TestFilterTargetsEnvelope(t *testing.T) {
	cases := []struct {
		in   string
		want bool
	}{
		{`tasks[0].result`, true},
		{`$.tasks[0].result`, true},
		{`$tasks[0]`, true},
		{`.tasks[0]`, true},
		{`status_code`, true},
		{`tasks_count`, true},
		// Stripped-shape paths should not match.
		{`$[?(@.x==1)]`, false},
		{`[?(@.x==1)]`, false},
		{`items[*].title`, false},
		{`result[0]`, false}, // `result` lives inside the envelope but is the post-strip root
		{``, false},
	}
	for _, c := range cases {
		if got := filterTargetsEnvelope(c.in); got != c.want {
			t.Errorf("filterTargetsEnvelope(%q) = %v, want %v", c.in, got, c.want)
		}
	}
}

func TestRewritePerlRegex(t *testing.T) {
	cases := []struct {
		in, want string
	}{
		// No regex literal: untouched.
		{`$.items[*].title`, `$.items[*].title`},
		// Bare =~ /.../ with no flags.
		{`?(@.x=~/foo/)`, `?(@.x=~ "foo")`},
		// Case-insensitive flag.
		{`?(@.x=~/foo/i)`, `?(@.x=~ "(?i)foo")`},
		// Whitespace before the slash is allowed.
		{`?(@.x =~ /foo/i)`, `?(@.x =~ "(?i)foo")`},
		// Escaped slash inside the literal becomes a bare slash.
		{`?(@.url=~/a\/b/)`, `?(@.url=~ "a/b")`},
		// Backslash-escapes (\d, \., \w) survive and get JSON-escaped.
		{`?(@.x=~/foo\.bar/)`, `?(@.x=~ "foo\\.bar")`},
		// The `g` flag is dropped (no-op in a predicate).
		{`?(@.x=~/foo/gi)`, `?(@.x=~ "(?i)foo")`},
		// Multiple flags.
		{`?(@.x=~/foo/ims)`, `?(@.x=~ "(?ims)foo")`},
	}
	for _, c := range cases {
		if got := rewritePerlRegex(c.in); got != c.want {
			t.Errorf("rewritePerlRegex(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// --- DefaultFields ------------------------------------------------------

func TestDefaultFields_ListOfObjects(t *testing.T) {
	v := []any{
		map[string]any{"title": "a", "url": "u1", "extra": 1.0},
		map[string]any{"title": "b", "url": "u2", "extra": 2.0},
	}
	out, err := Run(toJSON(t, v), Options{
		Format: "json", Limit: 0,
		DefaultFields: []string{"title", "url"},
	})
	if err != nil {
		t.Fatal(err)
	}
	var got []map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, out)
	}
	for _, row := range got {
		if _, ok := row["extra"]; ok {
			t.Fatalf("default-fields projection should have dropped extra: %v", row)
		}
	}
}

func TestDefaultFields_NonListRoot_NoOp(t *testing.T) {
	v := map[string]any{"title": "t", "url": "u", "extra": 1.0}
	out, err := Run(toJSON(t, v), Options{
		Format: "json", Limit: 0,
		DefaultFields: []string{"title"},
	})
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if _, ok := got["extra"]; !ok {
		t.Fatalf("non-list root must be no-op, got %v", got)
	}
}

func TestDefaultFields_IgnoredWhenFilterSet(t *testing.T) {
	v := []any{
		map[string]any{"title": "a", "url": "u1", "extra": 1.0},
	}
	out, err := Run(toJSON(t, v), Options{
		Format: "json", Limit: 0,
		DefaultFields: []string{"title"},
		Filter:        "$[*]",
	})
	if err != nil {
		t.Fatal(err)
	}
	// Filter takes precedence; extra must survive.
	var got []map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if _, ok := got[0]["extra"]; !ok {
		t.Fatalf("default-fields should have been skipped when Filter set: %v", got)
	}
}

// --- Limit --------------------------------------------------------------

func TestLimit_Default10(t *testing.T) {
	list := make([]any, 11)
	for i := range list {
		list[i] = map[string]any{"i": float64(i)}
	}
	out, err := Run(toJSON(t, list), Options{Format: "json", Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	var got []any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if len(got) != 10 {
		t.Fatalf("expected 10, got %d", len(got))
	}
}

func TestLimit_Zero_Unlimited(t *testing.T) {
	list := make([]any, 11)
	for i := range list {
		list[i] = map[string]any{"i": float64(i)}
	}
	out, err := Run(toJSON(t, list), Options{Format: "json", Limit: 0})
	if err != nil {
		t.Fatal(err)
	}
	var got []any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if len(got) != 11 {
		t.Fatalf("expected 11, got %d", len(got))
	}
}

func TestLimit_NonArray_NoOp(t *testing.T) {
	v := map[string]any{"a": 1.0}
	out, err := Run(toJSON(t, v), Options{Format: "json", Limit: 5})
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if got["a"] == nil {
		t.Fatalf("map root unexpectedly truncated: %v", got)
	}
}

// --- Format dispatch ----------------------------------------------------

func TestFormat_TOON(t *testing.T) {
	v := []any{
		map[string]any{"title": "a", "url": "u1"},
		map[string]any{"title": "b", "url": "u2"},
	}
	out, err := Run(toJSON(t, v), Options{Format: "toon", Limit: 0})
	if err != nil {
		t.Fatal(err)
	}
	s := string(out)
	// toon-go emits a tabular array with header and CSV-like rows.
	if !strings.Contains(s, "[2]") || !strings.Contains(s, "a,u1") {
		t.Fatalf("TOON output unexpected:\n%s", s)
	}
}

func TestFormat_JSON_ValidAndPretty(t *testing.T) {
	v := map[string]any{"a": 1.0, "b": "x"}
	out, err := Run(toJSON(t, v), Options{Format: "json", Limit: 0})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), "\n  ") {
		t.Fatalf("expected 2-space indent, got:\n%s", out)
	}
	var back map[string]any
	if err := json.Unmarshal(out, &back); err != nil {
		t.Fatalf("output not valid JSON: %v\n%s", err, out)
	}
}

func TestFormat_Table_ListOfObjects(t *testing.T) {
	v := []any{
		map[string]any{"title": "a", "url": "u1"},
		map[string]any{"title": "b", "url": "u2"},
	}
	out, err := Run(toJSON(t, v), Options{Format: "table", Limit: 0})
	if err != nil {
		t.Fatal(err)
	}
	s := string(out)
	if !strings.Contains(s, "title") || !strings.Contains(s, "url") {
		t.Fatalf("table header missing:\n%s", s)
	}
	if !strings.Contains(s, "u1") || !strings.Contains(s, "u2") {
		t.Fatalf("table rows missing:\n%s", s)
	}
}

func TestFormat_Table_FallsBackToJSON(t *testing.T) {
	// Non-tabular root → table encoder returns ErrNotTabular, pipeline falls back to JSON.
	v := map[string]any{"a": 1.0, "b": "x"}
	out, err := Run(toJSON(t, v), Options{Format: "table", Limit: 0})
	if err != nil {
		t.Fatal(err)
	}
	var back map[string]any
	if err := json.Unmarshal(out, &back); err != nil {
		t.Fatalf("expected JSON fallback, not valid JSON: %v\n%s", err, out)
	}
}

func TestFormat_Unknown_ReturnsUsageError(t *testing.T) {
	_, err := Run(toJSON(t, map[string]any{"a": 1}), Options{Format: "xml", Limit: 0})
	if err == nil {
		t.Fatal("expected error for unknown format")
	}
	e, ok := errs.AsDfseoError(err)
	if !ok {
		t.Fatalf("expected *errs.Error, got %T", err)
	}
	if e.Kind != errs.KindUsage {
		t.Fatalf("expected KindUsage, got %v", e.Kind)
	}
}

// --- FormatError --------------------------------------------------------

func TestFormatError_AllFormats(t *testing.T) {
	e := errs.NewAPI(40101, "Authentication failed", "/v3/appendix/user_data")

	// JSON
	outJSON := FormatError(e, Options{Format: "json"})
	var back map[string]any
	if err := json.Unmarshal(outJSON, &back); err != nil {
		t.Fatalf("json output not valid: %v\n%s", err, outJSON)
	}
	if back["ok"] != false {
		t.Fatalf("expected ok:false in json output, got %v", back)
	}

	// TOON — must at least be non-empty and contain the status_message string.
	outTOON := FormatError(e, Options{Format: "toon"})
	if !strings.Contains(string(outTOON), "Authentication failed") {
		t.Fatalf("TOON error output missing status_message:\n%s", outTOON)
	}

	// Table — non-tabular root falls back to JSON; must still be valid JSON.
	outTable := FormatError(e, Options{Format: "table"})
	if err := json.Unmarshal(outTable, &back); err != nil {
		t.Fatalf("table-fallback not valid JSON: %v\n%s", err, outTable)
	}
}

func TestFormatError_WrapsPlainError(t *testing.T) {
	out := FormatError(errors.New("boom"), Options{Format: "json"})
	var back map[string]any
	if err := json.Unmarshal(out, &back); err != nil {
		t.Fatalf("plain error wrap produced invalid JSON: %v", err)
	}
	if back["ok"] != false {
		t.Fatalf("expected ok:false, got %v", back)
	}
	if !strings.Contains(back["status_message"].(string), "boom") {
		t.Fatalf("expected boom in status_message, got %v", back)
	}
}

func TestFormatError_UnknownFormat_FallsBackToJSON(t *testing.T) {
	e := errs.NewUsage("bad flag")
	out := FormatError(e, Options{Format: "yaml"})
	var back map[string]any
	if err := json.Unmarshal(out, &back); err != nil {
		t.Fatalf("unknown format should fall back to JSON, got: %v\n%s", err, out)
	}
	if back["ok"] != false {
		t.Fatalf("expected ok:false, got %v", back)
	}
}

// --- Summary (FR-015) ---------------------------------------------------

// fullEnvelope models a typical DataForSEO response: top-level aggregates,
// one task with one result containing both scalar aggregates and an items[]
// list of objects.
func fullEnvelope() map[string]any {
	return map[string]any{
		"version":        "0.1.20240401",
		"status_code":    float64(20000),
		"status_message": "Ok.",
		"time":           "1.42 sec.",
		"cost":           0.002,
		"tasks_count":    float64(1),
		"tasks_error":    float64(0),
		"tasks": []any{map[string]any{
			"id":          "abc",
			"status_code": float64(20000),
			"result": []any{map[string]any{
				"keyword":          "pizza",
				"se_results_count": float64(2450000000),
				"items_count":      float64(5),
				"items": []any{
					map[string]any{"title": "t1", "url": "u1"},
					map[string]any{"title": "t2", "url": "u2"},
					map[string]any{"title": "t3", "url": "u3"},
					map[string]any{"title": "t4", "url": "u4"},
					map[string]any{"title": "t5", "url": "u5"},
				},
				// Nested object — must be dropped by --summary's "skim".
				"nested": map[string]any{"keep": "out", "of": "summary"},
			}},
		}},
	}
}

func TestSummary_KeepsEnvelopeAggregatesAndCountsItems(t *testing.T) {
	out, err := Run(toJSON(t, fullEnvelope()), Options{Format: "json", Summary: true, Limit: 2})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, out)
	}

	// Envelope aggregates retained.
	for _, k := range []string{"status_code", "status_message", "time", "cost", "tasks_count", "tasks_error", "version"} {
		if _, ok := got[k]; !ok {
			t.Errorf("expected envelope aggregate %q in summary, missing in %v", k, got)
		}
	}
	// Result-level scalars retained.
	if got["keyword"] != "pizza" {
		t.Errorf("expected keyword=pizza, got %v", got["keyword"])
	}
	if got["items_count"] == nil {
		t.Errorf("expected items_count to be retained")
	}
	// Items list collapsed to {count, items}, truncated to limit=2.
	itemsBlock, ok := got["items"].(map[string]any)
	if !ok {
		t.Fatalf("expected items to be {count, items} object, got %T: %v", got["items"], got["items"])
	}
	if c, _ := itemsBlock["count"].(float64); c != 5 {
		t.Errorf("expected items.count=5, got %v", itemsBlock["count"])
	}
	itemsArr, _ := itemsBlock["items"].([]any)
	if len(itemsArr) != 2 {
		t.Errorf("expected truncation to 2 items, got %d", len(itemsArr))
	}
	// Nested object must be dropped (skim semantics).
	if _, ok := got["nested"]; ok {
		t.Errorf("expected nested object to be dropped under --summary, got %v", got["nested"])
	}
	// tasks[] envelope must be dropped (the inner aggregates are flattened).
	if _, ok := got["tasks"]; ok {
		t.Errorf("expected tasks[] to be dropped under --summary, got tasks present")
	}
}

func TestSummary_NoAggregateFields_StillReturnsEnvelopeAggregates(t *testing.T) {
	// Envelope where the inner result has no list-typed fields — summary
	// should still return envelope+scalar aggregates without erroring.
	env := map[string]any{
		"status_code":    float64(20000),
		"status_message": "Ok.",
		"cost":           0.002,
		"tasks_count":    float64(1),
		"tasks": []any{map[string]any{
			"result": []any{map[string]any{
				"target":            "example.com",
				"backlinks":         float64(184392),
				"referring_domains": float64(4821),
			}},
		}},
	}
	out, err := Run(toJSON(t, env), Options{Format: "json", Summary: true, Limit: 10})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, out)
	}
	if got["status_code"] == nil || got["cost"] == nil {
		t.Errorf("expected envelope aggregates retained, got %v", got)
	}
	if got["target"] != "example.com" {
		t.Errorf("expected scalar 'target' retained, got %v", got["target"])
	}
	if got["backlinks"] == nil {
		t.Errorf("expected scalar 'backlinks' retained, got %v", got)
	}
}

func TestSummary_LimitZero_KeepsAllItems(t *testing.T) {
	// limit=0 (unlimited) must keep all items but still wrap as {count,items}.
	out, err := Run(toJSON(t, fullEnvelope()), Options{Format: "json", Summary: true, Limit: 0})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, out)
	}
	itemsBlock, _ := got["items"].(map[string]any)
	itemsArr, _ := itemsBlock["items"].([]any)
	if len(itemsArr) != 5 {
		t.Errorf("limit=0 should keep all 5 items, got %d", len(itemsArr))
	}
	if c, _ := itemsBlock["count"].(float64); c != 5 {
		t.Errorf("count=5 expected, got %v", c)
	}
}

func TestSummary_PlusRaw_ReturnsUsageError(t *testing.T) {
	_, err := Run(toJSON(t, fullEnvelope()), Options{Format: "json", Summary: true, Raw: true})
	if err == nil {
		t.Fatal("expected error for --summary + --raw")
	}
	e, ok := errs.AsDfseoError(err)
	if !ok {
		t.Fatalf("expected *errs.Error, got %T", err)
	}
	if e.Kind != errs.KindUsage {
		t.Fatalf("expected KindUsage (exit 1), got %v", e.Kind)
	}
	if !strings.Contains(e.StatusMessage, "summary") || !strings.Contains(e.StatusMessage, "raw") {
		t.Errorf("expected hint mentioning --summary and --raw, got %q", e.StatusMessage)
	}
}

func TestSummary_FilterWins(t *testing.T) {
	// When both --summary and --filter are set, filter takes precedence:
	// the normal envelope-strip → filter pipeline runs and the summary
	// transform is skipped entirely. We assert by extracting items[*].title
	// and confirming the result is a flat list of strings (NOT a {count,items}
	// summary object).
	out, err := Run(toJSON(t, fullEnvelope()), Options{
		Format:  "json",
		Summary: true,
		Filter:  "items[*].title",
		Limit:   0,
	})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	var got []any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("expected flat list (filter precedence), not summary object: %v\n%s", err, out)
	}
	if len(got) != 5 {
		t.Errorf("expected 5 titles from filter, got %d: %v", len(got), got)
	}
}

func TestSummary_NonEnvelopeRoot_NoOp(t *testing.T) {
	// A plain list of objects (already-stripped or non-DFS payload) should
	// pass through unchanged when --summary is set.
	v := []any{
		map[string]any{"title": "a"},
		map[string]any{"title": "b"},
	}
	out, err := Run(toJSON(t, v), Options{Format: "json", Summary: true, Limit: 0})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	var got []any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("non-envelope summary should pass through, got: %v\n%s", err, out)
	}
	if len(got) != 2 {
		t.Errorf("expected passthrough of 2 items, got %d", len(got))
	}
}

// --- Misc ---------------------------------------------------------------

func TestRun_InvalidJSON(t *testing.T) {
	_, err := Run([]byte("not json"), Options{Format: "json"})
	if err == nil {
		t.Fatal("expected error on invalid JSON")
	}
	e, ok := errs.AsDfseoError(err)
	if !ok {
		t.Fatalf("expected *errs.Error, got %T", err)
	}
	if e.Kind != errs.KindAPI {
		t.Fatalf("expected KindAPI for upstream misbehavior, got %v", e.Kind)
	}
}
