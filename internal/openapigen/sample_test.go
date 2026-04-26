package openapigen

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestExtractResponseSample_FromExample exercises priority (1): an explicit
// `example:` on the response schema is returned verbatim (re-encoded as
// pretty JSON). DataForSEO doesn't actually emit response examples today,
// but the extractor must handle them for robustness against future spec
// changes.
func TestExtractResponseSample_FromExample(t *testing.T) {
	doc := &openAPIDoc{
		Paths: map[string]openAPIPathItem{
			"/v3/serp/google/organic/live/regular": {
				Post: &openAPIOperation{
					Responses: map[string]openAPIResponse{
						"200": {
							Content: map[string]openAPIMediaType{
								"application/json": {
									Schema: &openAPISchema{
										Example: map[string]any{
											"status_code": 20000,
											"tasks": []any{
												map[string]any{"id": "abc"},
											},
										},
									},
								},
							},
						},
					},
				},
			},
		},
	}
	got := ExtractResponseSample(doc, "serp/google/organic/live/regular", "POST")
	if got == "" {
		t.Fatal("expected a sample, got empty")
	}
	if !strings.Contains(got, `"status_code": 20000`) {
		t.Errorf("expected status_code in output, got:\n%s", got)
	}
	if !strings.HasSuffix(got, "\n") {
		t.Error("expected trailing newline")
	}
	// Round-trip parse so a downstream consumer can be sure it's valid JSON.
	var parsed map[string]any
	if err := json.Unmarshal([]byte(got), &parsed); err != nil {
		t.Errorf("output is not valid JSON: %v", err)
	}
}

// TestExtractResponseSample_FromSchemaStub exercises priority (3): no
// explicit example but a referenced schema → derive a stub. The stub must
// carry a `_note` flag so a consumer doesn't mistake it for a recorded
// response.
func TestExtractResponseSample_FromSchemaStub(t *testing.T) {
	doc := &openAPIDoc{
		Paths: map[string]openAPIPathItem{
			"/v3/labs/overview": {
				Post: &openAPIOperation{
					Responses: map[string]openAPIResponse{
						"200": {
							Content: map[string]openAPIMediaType{
								"application/json": {
									Schema: &openAPISchema{
										Ref: "#/components/schemas/LabsOverviewResponseInfo",
									},
								},
							},
						},
					},
				},
			},
		},
		Components: openAPIComponents{
			Schemas: map[string]*openAPISchema{
				"LabsOverviewResponseInfo": {
					Type: "object",
					AllOf: []*openAPISchema{
						{
							Type: "object",
							Properties: map[string]*openAPISchema{
								"version":     {Type: "string"},
								"status_code": {Type: "integer"},
							},
						},
						{
							Type: "object",
							Properties: map[string]*openAPISchema{
								"tasks": {
									Type: "array",
									Items: &openAPISchema{
										Type: "object",
										Properties: map[string]*openAPISchema{
											"id":     {Type: "string"},
											"result": {Type: "array", Items: &openAPISchema{Type: "object"}},
										},
									},
								},
							},
						},
					},
				},
			},
		},
	}

	got := ExtractResponseSample(doc, "labs/overview", "POST")
	if got == "" {
		t.Fatal("expected stub, got empty")
	}
	if !strings.Contains(got, "_note") {
		t.Errorf("stub missing _note marker:\n%s", got)
	}
	if !strings.Contains(got, "tasks") {
		t.Errorf("stub missing tasks key (allOf merge):\n%s", got)
	}
	if !strings.Contains(got, "status_code") {
		t.Errorf("stub missing status_code (allOf merge):\n%s", got)
	}
}

// TestExtractResponseSample_NoSourceReturnsEmpty asserts that when neither
// example nor schema is reachable, the extractor returns "" so the caller
// leaves response_sample untouched.
func TestExtractResponseSample_NoSourceReturnsEmpty(t *testing.T) {
	doc := &openAPIDoc{
		Paths: map[string]openAPIPathItem{
			"/v3/x": {
				Get: &openAPIOperation{
					Responses: map[string]openAPIResponse{
						"200": {Content: map[string]openAPIMediaType{}},
					},
				},
			},
		},
	}
	if got := ExtractResponseSample(doc, "x", "GET"); got != "" {
		t.Errorf("expected empty, got %q", got)
	}
}

// TestExtractResponseSample_UnknownPath asserts the extractor doesn't panic
// (and returns empty) when the path simply isn't in the spec.
func TestExtractResponseSample_UnknownPath(t *testing.T) {
	doc := &openAPIDoc{Paths: map[string]openAPIPathItem{}}
	if got := ExtractResponseSample(doc, "nope/never/here", "POST"); got != "" {
		t.Errorf("expected empty, got %q", got)
	}
}

// TestExtractResponseSample_MethodMismatch covers the case where the path
// exists but only declares the other verb.
func TestExtractResponseSample_MethodMismatch(t *testing.T) {
	doc := &openAPIDoc{
		Paths: map[string]openAPIPathItem{
			"/v3/x": {
				Get: &openAPIOperation{
					Responses: map[string]openAPIResponse{
						"200": {
							Content: map[string]openAPIMediaType{
								"application/json": {
									Schema: &openAPISchema{Example: map[string]any{"k": 1}},
								},
							},
						},
					},
				},
			},
		},
	}
	// Path exists with GET, but caller asks for POST.
	if got := ExtractResponseSample(doc, "x", "POST"); got != "" {
		t.Errorf("expected empty for method mismatch, got %q", got)
	}
}

// TestStubFromSchema_RecursionGuard ensures cyclic refs don't blow the
// stack. The DataForSEO spec rarely cycles, but the helper must still be
// safe for spec churn.
func TestStubFromSchema_RecursionGuard(t *testing.T) {
	schemas := map[string]*openAPISchema{
		"Node": {
			Type: "object",
			Properties: map[string]*openAPISchema{
				"value": {Type: "string"},
				"next":  {Ref: "#/components/schemas/Node"},
			},
		},
	}
	stub := stubFromSchema(&openAPISchema{Ref: "#/components/schemas/Node"}, schemas, 0, map[string]struct{}{})
	if stub == nil {
		t.Fatal("expected non-nil stub even for cycles")
	}
	out, _ := json.Marshal(stub)
	if !strings.Contains(string(out), "value") {
		t.Errorf("stub missing value key: %s", out)
	}
}

// TestTrimSampleEssentials_TasksAndResultCapped verifies the
// DataForSEO-aware trim rules: tasks[] and result[] are capped at 1, every
// other array at 5.
func TestTrimSampleEssentials_TasksAndResultCapped(t *testing.T) {
	sample := `{
  "status_code": 20000,
  "tasks": [
    {"id": "t1", "result": [{"items": [1,2,3,4,5,6,7,8]}, {"items": [9]}]},
    {"id": "t2", "result": []},
    {"id": "t3", "result": []}
  ]
}`
	got := TrimSampleEssentials(sample)
	var parsed map[string]any
	if err := json.Unmarshal([]byte(got), &parsed); err != nil {
		t.Fatalf("trimmed output is not valid JSON: %v\n%s", err, got)
	}
	tasks, ok := parsed["tasks"].([]any)
	if !ok {
		t.Fatalf("tasks not array: %T", parsed["tasks"])
	}
	if len(tasks) != 1 {
		t.Errorf("tasks not capped to 1, got %d", len(tasks))
	}
	first := tasks[0].(map[string]any)
	results := first["result"].([]any)
	if len(results) != 1 {
		t.Errorf("result not capped to 1, got %d", len(results))
	}
	items := results[0].(map[string]any)["items"].([]any)
	if len(items) != 5 {
		t.Errorf("items not capped to 5, got %d", len(items))
	}
}

// TestTrimSampleEssentials_PreservesScalars makes sure the trim helper
// only touches arrays — scalars and short arrays survive unchanged.
func TestTrimSampleEssentials_PreservesScalars(t *testing.T) {
	sample := `{"a": 1, "b": "hi", "c": [1, 2]}`
	got := TrimSampleEssentials(sample)
	var parsed map[string]any
	if err := json.Unmarshal([]byte(got), &parsed); err != nil {
		t.Fatalf("not valid JSON: %v", err)
	}
	if parsed["a"].(float64) != 1 {
		t.Errorf("a mangled: %v", parsed["a"])
	}
	if parsed["b"].(string) != "hi" {
		t.Errorf("b mangled: %v", parsed["b"])
	}
	if len(parsed["c"].([]any)) != 2 {
		t.Errorf("short array c was clipped: %v", parsed["c"])
	}
}

// TestTrimSampleEssentials_PassesThroughInvalidJSON ensures hand-curated
// non-JSON samples (rare but possible — a YAML scalar) survive untouched.
func TestTrimSampleEssentials_PassesThroughInvalidJSON(t *testing.T) {
	sample := "not-json-just-a-string"
	if got := TrimSampleEssentials(sample); got != sample {
		t.Errorf("invalid input was modified: %q -> %q", sample, got)
	}
}
