package openapigen

import (
	"encoding/json"
	"strings"
)

// ExtractResponseSample tries to derive a response_sample for a single
// (path, method) pair from the OpenAPI spec.
//
// Source priority (FR-033 §b fallback):
//  1. operation.responses["200"].content["application/json"].schema.example
//  2. operation.responses["200"].content["application/json"].examples (the
//     first named example's `value` field — OpenAPI 3.0+ shape)
//  3. a stub object derived from the response schema (recursive walk,
//     respecting nested $ref → components.schemas resolution and stopping
//     at a small depth so deeply-nested DataForSEO response bodies stay
//     readable in --help).
//
// Returns "" when every source comes up empty so the caller can leave the
// entry's response_sample untouched (preserving any sandbox-recorded value
// from a future maintainer pass).
//
// The output is a pretty-printed JSON string ready to drop into a YAML
// scalar — two-space indent, trailing newline. Stub samples are explicitly
// flagged via a "_note" key so an LLM consumer doesn't mistake the
// scaffolded zero-values for a real DataForSEO response.
func ExtractResponseSample(doc *openAPIDoc, path, method string) string {
	if doc == nil {
		return ""
	}

	op := lookupOperation(doc, path, method)
	if op == nil {
		return ""
	}

	resp, ok := op.Responses["200"]
	if !ok {
		// Fall back to whichever 2xx exists — DataForSEO only uses 200,
		// but defensively probe the rest so we don't silently lose samples
		// if the spec ever pluralizes.
		for code, r := range op.Responses {
			if strings.HasPrefix(code, "2") {
				resp = r
				ok = true
				break
			}
		}
	}
	if !ok {
		return ""
	}

	mt, ok := resp.Content["application/json"]
	if !ok {
		// Permissive: try the first available content-type.
		for _, m := range resp.Content {
			mt = m
			ok = true
			break
		}
	}
	if !ok || mt.Schema == nil {
		return ""
	}

	// (1) explicit example on the schema
	if mt.Schema.Example != nil {
		return prettyJSONOrEmpty(mt.Schema.Example)
	}

	// (2) deferred to (3): the openAPIMediaType struct doesn't currently
	// model a top-level `examples:` map. DataForSEO doesn't emit those on
	// responses anyway — the curator can hand-paste if a future spec ever
	// does. Keeping the parsing surface narrow saves us a yaml.v3 round
	// trip on each call.

	// (3) schema-derived stub
	stub := stubFromSchema(mt.Schema, doc.Components.Schemas, 0, make(map[string]struct{}))
	if stub == nil {
		return ""
	}
	wrapper := map[string]any{
		"_note":  "stub generated from OpenAPI response schema; structure only, values are placeholders",
		"sample": stub,
	}
	return prettyJSONOrEmpty(wrapper)
}

// lookupOperation finds the operation matching path+method. Path matching
// tolerates the optional "/v3/" prefix the spec uses on every entry — the
// registry stores paths without it, so we probe both forms.
func lookupOperation(doc *openAPIDoc, path, method string) *openAPIOperation {
	method = strings.ToUpper(strings.TrimSpace(method))
	candidates := []string{path, "/v3/" + strings.TrimPrefix(path, "/"), "/" + strings.TrimPrefix(path, "/")}
	for _, p := range candidates {
		item, ok := doc.Paths[p]
		if !ok {
			continue
		}
		switch method {
		case "GET":
			if item.Get != nil {
				return item.Get
			}
		case "POST":
			if item.Post != nil {
				return item.Post
			}
		case "PUT":
			if item.Put != nil {
				return item.Put
			}
		case "DELETE":
			if item.Delete != nil {
				return item.Delete
			}
		}
	}
	return nil
}

// maxStubDepth caps recursion so deeply-nested response shapes (DataForSEO's
// SerpItemInfo trees can chain ~10 levels) don't produce a multi-kilobyte
// help block. Twelve matches the typical envelope→tasks→result→items→item
// chain (nominally 5 user-visible levels) plus the transparent $ref/oneOf/
// allOf hops on each side: each user-visible level tends to consume 2-3
// recursion frames in the spec because TaskInfo / ResultInfo schemas wrap
// their concrete properties under allOf+$ref.
const maxStubDepth = 12

// stubFromSchema walks an OpenAPI schema and returns a placeholder Go value
// that round-trips through encoding/json into a structurally faithful but
// minimal sample. Refs are resolved against components; cycles are guarded
// with a per-call seen-set.
func stubFromSchema(s *openAPISchema, schemas map[string]*openAPISchema, depth int, seen map[string]struct{}) any {
	if s == nil || depth > maxStubDepth {
		return nil
	}

	// Schema-level example wins at any depth — the spec author knows best.
	if s.Example != nil {
		return s.Example
	}

	if s.Ref != "" {
		if _, cycle := seen[s.Ref]; cycle {
			return nil
		}
		seen[s.Ref] = struct{}{}
		defer delete(seen, s.Ref)
		return stubFromSchema(resolveRef(s.Ref, schemas), schemas, depth+1, seen)
	}

	// Composition: pick the first concrete branch we can render.
	for _, child := range s.AllOf {
		if v := stubFromSchema(child, schemas, depth+1, seen); v != nil {
			// allOf merge: if both halves produce maps, fold them so a
			// BaseResponseInfo-derived stub keeps its envelope keys when
			// composed with a per-endpoint task array (the typical
			// DataForSEO response info shape).
			if m1, ok := v.(map[string]any); ok {
				for _, other := range s.AllOf {
					if other == child {
						continue
					}
					if v2 := stubFromSchema(other, schemas, depth+1, seen); v2 != nil {
						if m2, ok := v2.(map[string]any); ok {
							for k, val := range m2 {
								m1[k] = val
							}
						}
					}
				}
				return m1
			}
			return v
		}
	}
	for _, child := range s.OneOf {
		if v := stubFromSchema(child, schemas, depth+1, seen); v != nil {
			return v
		}
	}
	for _, child := range s.AnyOf {
		if v := stubFromSchema(child, schemas, depth+1, seen); v != nil {
			return v
		}
	}

	switch strings.ToLower(s.Type) {
	case "object":
		// Walk properties first when present. If empty, fall through to
		// the oneOf/anyOf branches below — DataForSEO's spec uses
		// `type: object` alongside `oneOf: [$ref: TaskInfo]` to express
		// "this is an envelope that resolves to a concrete schema", and
		// we want the concrete schema's properties, not an empty map.
		if len(s.Properties) > 0 {
			out := make(map[string]any, len(s.Properties))
			for name, prop := range s.Properties {
				out[name] = stubFromSchema(prop, schemas, depth+1, seen)
			}
			return out
		}
		// fall through: try oneOf/anyOf below before defaulting to {}.
	case "array":
		if s.Items == nil {
			return []any{}
		}
		// Single-element array is enough to convey the item shape; the
		// trim helper later guarantees we never blow past 5 items even if
		// the spec example was longer.
		item := stubFromSchema(s.Items, schemas, depth+1, seen)
		if item == nil {
			return []any{}
		}
		return []any{item}
	case "integer":
		if s.Default != nil {
			return s.Default
		}
		return 0
	case "number":
		if s.Default != nil {
			return s.Default
		}
		return 0.0
	case "boolean":
		if s.Default != nil {
			return s.Default
		}
		return false
	case "string":
		if s.Default != nil {
			return s.Default
		}
		if len(s.Enum) > 0 {
			return s.Enum[0]
		}
		return ""
	}

	// No type field, but properties present — treat as object.
	if len(s.Properties) > 0 {
		out := make(map[string]any, len(s.Properties))
		for name, prop := range s.Properties {
			out[name] = stubFromSchema(prop, schemas, depth+1, seen)
		}
		return out
	}

	return nil
}

// prettyJSONOrEmpty marshals v to indented JSON. Returns "" on error so
// callers can treat "couldn't render" the same as "no source".
func prettyJSONOrEmpty(v any) string {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return ""
	}
	out := string(b)
	if !strings.HasSuffix(out, "\n") {
		out += "\n"
	}
	return out
}

// TrimSampleEssentials accepts a JSON-encoded sample and trims oversized
// arrays inside it down to a representative head (default 5 items per
// list). The shape is preserved so an LLM consumer still sees the keys it
// needs; only repeated list items are shortened.
//
// Two arrays get special "DataForSEO-aware" treatment:
//   - tasks[] is capped at 1 (the response always batches per task; one
//     example is enough to convey the per-task shape).
//   - tasks[].result[] is capped at 1 for the same reason.
//
// All other arrays are capped at 5 items. If the input isn't valid JSON
// the original string is returned unchanged — the maintainer's hand-crafted
// samples stay safe.
func TrimSampleEssentials(sample string) string {
	const otherArrayCap = 5
	if strings.TrimSpace(sample) == "" {
		return sample
	}
	var parsed any
	if err := json.Unmarshal([]byte(sample), &parsed); err != nil {
		return sample
	}
	trimmed := trimArraysIn(parsed, "", otherArrayCap)
	out, err := json.MarshalIndent(trimmed, "", "  ")
	if err != nil {
		return sample
	}
	s := string(out)
	if !strings.HasSuffix(s, "\n") {
		s += "\n"
	}
	return s
}

// trimArraysIn walks v and caps arrays per the DataForSEO conventions in the
// TrimSampleEssentials docs. parentKey is the map key the current value
// lives under (or "" at the root) so we can apply the tasks[]/result[]
// special cases.
func trimArraysIn(v any, parentKey string, otherCap int) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, val := range t {
			out[k] = trimArraysIn(val, k, otherCap)
		}
		return out
	case []any:
		cap := otherCap
		switch parentKey {
		case "tasks", "result":
			cap = 1
		}
		if len(t) > cap {
			t = t[:cap]
		}
		out := make([]any, len(t))
		for i, item := range t {
			out[i] = trimArraysIn(item, parentKey, otherCap)
		}
		return out
	default:
		return t
	}
}
