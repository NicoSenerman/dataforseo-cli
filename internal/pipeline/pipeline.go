// Package pipeline orchestrates the response transform chain that converts a
// raw DataForSEO JSON response into the bytes the CLI prints on stdout.
//
// Stages, in order, from Run:
//
//  1. Parse the JSON with json.Number preserved (numeric precision for TOON).
//  2. Envelope strip (FR-012): if !Raw and the root is a DataForSEO envelope,
//     unwrap toward the most-useful inner payload. Precedence:
//     - single tasks[] entry with single result[] entry → that result[0];
//     - multiple tasks[] entries each with result[] → all result[] arrays
//       concatenated into one flat list;
//     - tasks[0].result missing/empty → tasks[0] itself;
//     - otherwise the envelope is left alone.
//  3. JSONPath filter (FR-013): if Filter != "" apply it. The engine is
//     github.com/ohler55/ojg/jp because it exposes a clean AST and a
//     mature wildcard/slice model. ojg does not natively support the TOON-doc
//     object-projection syntax items[*].{title,url}, so pipeline detects the
//     trailing `.{a,b,...}` suffix, strips it, runs the bare path, and then
//     projects the requested keys over the result list. Invalid paths yield
//     errs.NewFilter for exit code 4 per FR-045.
//  4. Default-fields projection (FR-016 partial): if Filter == "" and !Raw and
//     DefaultFields is non-empty, and the current root is a list of objects,
//     keep only those keys. Any other root shape is a silent no-op — this is
//     opportunistic; registry authors decide which endpoints set default fields.
//     The convention is "dotted-or-bare keys applied shallowly against each
//     item in a list root" (the `items[*].{k1,k2}` idiom in list form).
//  5. Limit (FR-014): when the current root is a list, truncate to Options.Limit
//     (default 10, 0 = unlimited). Non-list roots are untouched.
//  6. Format (FR-010, FR-011): encode with the chosen format. Unknown formats
//     yield errs.NewUsage for exit code 1.
//
// The package deliberately does not know about cache, http, or auth — those
// layers feed pipeline raw bytes and decide what to do with the encoded result.
package pipeline

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/KLIXPERT-io/dataforseo-cli/internal/errs"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/format"
	"github.com/ohler55/ojg/jp"
)

// Options captures the global flags that shape the pipeline.
type Options struct {
	// Format selects the output encoder: "toon" (default) | "json" | "table".
	Format string
	// Filter is a JSONPath expression applied after envelope strip. Empty = none.
	Filter string
	// Raw, when true, skips envelope strip (FR-012) and default-field projection.
	Raw bool
	// Limit caps list-shaped roots at N elements (FR-014). 0 = unlimited. The
	// CLI's root command binds the default to 10, so this field being 0 here
	// means the caller explicitly asked for no truncation.
	Limit int
	// Summary collapses the response to envelope aggregates plus the first
	// --limit entries of any list inside tasks[0].result[0] (FR-015). Mutually
	// exclusive with Raw. Filter wins when both Filter and Summary are set.
	Summary bool
	// DefaultFields is a per-endpoint curated list of keys to project over a
	// list-shaped root when no Filter is set and Raw is false (FR-016 partial).
	// Keys are treated as shallow bare keys (e.g. "title", "url").
	DefaultFields []string
}

// Run transforms raw into the bytes the CLI will print. Errors are always
// *errs.Error so the caller can map them through errs.ExitCode.
func Run(raw []byte, opts Options) ([]byte, error) {
	if opts.Summary && opts.Raw {
		return nil, errs.NewUsage("--summary and --raw are mutually exclusive (drop one)")
	}
	v, err := parseJSON(raw)
	if err != nil {
		return nil, err
	}
	// Summary mode short-circuits the normal envelope-strip path: the envelope
	// is exactly where the aggregate fields live, so we collapse on the
	// pre-strip shape. Filter takes precedence over summary (FR-013 + FR-015):
	// when both are set we still apply summary's envelope-aware view first
	// only if the filter is unset; otherwise fall through to the normal
	// strip+filter pipeline.
	if opts.Summary && opts.Filter == "" {
		v = applySummary(v, opts.Limit)
		return encode(v, opts.Format)
	}
	// Strip the envelope by default, unless --raw is set or the filter clearly
	// targets envelope-only keys (e.g. `tasks[0].result`). The auto-skip lets
	// users write the most natural path without remembering --raw.
	if !opts.Raw && !(opts.Filter != "" && filterTargetsEnvelope(opts.Filter)) {
		v = stripEnvelope(v)
	}
	if opts.Filter != "" {
		v, err = applyFilter(v, opts.Filter)
		if err != nil {
			return nil, err
		}
	} else if !opts.Raw && len(opts.DefaultFields) > 0 {
		v = applyDefaultFields(v, opts.DefaultFields)
	}
	v = applyLimit(v, opts.Limit)
	return encode(v, opts.Format)
}

// FormatError renders err as bytes in the chosen format. Non-*errs.Error
// values are wrapped via errs.NewUsage so the output always carries the
// FR-044 shape (ok:false, status_code, status_message, hint, endpoint, cached).
//
// FormatError intentionally does NOT apply envelope strip, filter, or limit —
// an error envelope is already the payload. Unknown --format falls back to
// JSON so the caller still sees something useful.
func FormatError(err error, opts Options) []byte {
	e, ok := errs.AsDfseoError(err)
	if !ok {
		e = errs.NewUsage(err.Error())
	}
	// Marshal via the *Error's own MarshalJSON so the FR-044 key order is
	// preserved, then re-decode into a generic any so downstream encoders can
	// format it uniformly.
	buf, merr := json.Marshal(e)
	if merr != nil {
		// Pathological: fall back to a terse plain-text line.
		return []byte("status_message: " + e.StatusMessage + "\n")
	}
	var v any
	dec := json.NewDecoder(bytes.NewReader(buf))
	dec.UseNumber()
	if derr := dec.Decode(&v); derr != nil {
		return []byte("status_message: " + e.StatusMessage + "\n")
	}
	out, eerr := encode(v, opts.Format)
	if eerr != nil {
		// Unknown format (or encoder hiccup) — degrade to JSON.
		out, _ = format.EncodeJSON(v)
	}
	return out
}

// parseJSON decodes raw with json.Number preserved so large integers (IDs,
// credit totals) survive the round trip through TOON and back.
func parseJSON(raw []byte) (any, error) {
	var v any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return nil, errs.NewAPI(0, "response was not valid JSON", "")
	}
	return v, nil
}

// stripEnvelope applies the FR-012 precedence, returning the unwrapped root or
// v itself if v is not a DataForSEO envelope.
func stripEnvelope(v any) any {
	m, ok := v.(map[string]any)
	if !ok {
		return v
	}
	if !looksLikeEnvelope(m) {
		return v
	}
	tasksAny, hasTasks := m["tasks"]
	tasks, tasksOK := tasksAny.([]any)
	if !hasTasks || !tasksOK || len(tasks) == 0 {
		// Shape says envelope but no tasks — just hand back the envelope (or
		// tasks[0] would be nonsense). Callers using --raw can still see everything.
		return v
	}
	// Collect per-task results.
	type taskView struct {
		m      map[string]any
		result []any
	}
	views := make([]taskView, 0, len(tasks))
	for _, t := range tasks {
		tm, ok := t.(map[string]any)
		if !ok {
			continue
		}
		rAny := tm["result"]
		r, _ := rAny.([]any)
		views = append(views, taskView{m: tm, result: r})
	}
	if len(views) == 0 {
		return v
	}
	// Single task.
	if len(views) == 1 {
		only := views[0]
		if len(only.result) == 1 {
			return only.result[0]
		}
		if len(only.result) == 0 {
			return only.m
		}
		return only.result
	}
	// Multiple tasks — concatenate their result arrays, falling back to the
	// task object itself when one task has no result (so nothing is silently
	// dropped).
	merged := make([]any, 0)
	anyResult := false
	for _, tv := range views {
		if len(tv.result) > 0 {
			merged = append(merged, tv.result...)
			anyResult = true
		}
	}
	if anyResult {
		return merged
	}
	// No task had any result; return the tasks list so the user sees metadata.
	anyTasks := make([]any, 0, len(views))
	for _, tv := range views {
		anyTasks = append(anyTasks, tv.m)
	}
	return anyTasks
}

func looksLikeEnvelope(m map[string]any) bool {
	if _, ok := m["tasks"]; ok {
		return true
	}
	if _, ok := m["tasks_count"]; ok {
		return true
	}
	if _, ok := m["tasks_error"]; ok {
		return true
	}
	_, hasCode := m["status_code"]
	_, hasMsg := m["status_message"]
	return hasCode && hasMsg
}

// objProjectionRe matches a trailing object-projection suffix of the form
// `.{k1,k2,k3}` at the end of a JSONPath. Keys accept typical identifier
// characters (letters, digits, underscore, hyphen, dot for nested keys).
var objProjectionRe = regexp.MustCompile(`\.\{([A-Za-z_][A-Za-z0-9_.\-]*(?:\s*,\s*[A-Za-z_][A-Za-z0-9_.\-]*)*)\}\s*$`)

// applyFilter runs a JSONPath filter over v. It first peels off the
// TOON-style object-projection suffix `.{a,b,...}` (which ojg does not parse),
// runs the bare path through ojg, and then projects the requested keys over
// each object it finds. Bare paths pass through unchanged.
//
// As a portability shim, when the post-strip root is a flat list (multi-result
// endpoints like serp/google/locations) and the filter's first segment is the
// literal key `items`, the root is wrapped in {items: list} for the duration
// of the filter. This lets the same `items[*]...` filter shape work uniformly
// across endpoints whose strip output is an object-with-items vs. a bare list.
func applyFilter(v any, filter string) (any, error) {
	filter = rewritePerlRegex(filter)
	base, projKeys := splitObjectProjection(filter)
	if list, ok := v.([]any); ok && pathStartsWithItems(base) {
		v = map[string]any{"items": list}
	}
	expr, err := jp.ParseString(ensureLeadingDollar(base))
	if err != nil {
		return nil, errs.NewFilter("jsonpath error: " + err.Error())
	}
	result := expr.Get(v)
	// ojg always returns []any from Get — a single match is a 1-element slice.
	// Unwrap singletons when the filter clearly names a single element.
	unwrapped := unwrapSingleton(result, base)
	if len(projKeys) == 0 {
		return unwrapped, nil
	}
	return projectKeys(unwrapped, projKeys), nil
}

// splitObjectProjection peels the trailing `.{a,b,...}` off a filter. Returns
// the bare path and the list of keys. When no projection is present, returns
// the input untouched with a nil key slice.
func splitObjectProjection(filter string) (string, []string) {
	f := strings.TrimSpace(filter)
	loc := objProjectionRe.FindStringSubmatchIndex(f)
	if loc == nil {
		return f, nil
	}
	base := f[:loc[0]]
	rawKeys := f[loc[2]:loc[3]]
	keys := strings.Split(rawKeys, ",")
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		if k = strings.TrimSpace(k); k != "" {
			out = append(out, k)
		}
	}
	return base, out
}

// ensureLeadingDollar prepends "$." or "$" so the user can write either
// `$.items[*]` or `items[*]` or `.items[*]`.
func ensureLeadingDollar(path string) string {
	p := strings.TrimSpace(path)
	switch {
	case p == "" || p == "$":
		return "$"
	case strings.HasPrefix(p, "$"):
		return p
	case strings.HasPrefix(p, "."):
		return "$" + p
	case strings.HasPrefix(p, "["):
		return "$" + p
	default:
		return "$." + p
	}
}

// unwrapSingleton decides whether to return result as-is (a list) or as a
// single value. Heuristic: if the path contains a wildcard/slice/descent
// (`*`, `[*]`, `..`), the caller wanted a list; otherwise they named a single
// concrete location and we return result[0].
func unwrapSingleton(result []any, base string) any {
	if len(result) == 1 && !pathIsMultivalued(base) {
		return result[0]
	}
	// Promote the concrete slice type for downstream code that type-switches on []any.
	out := make([]any, len(result))
	copy(out, result)
	return out
}

func pathIsMultivalued(path string) bool {
	return strings.Contains(path, "[*]") ||
		strings.Contains(path, "..") ||
		strings.Contains(path, "*") ||
		strings.Contains(path, ":") ||
		strings.Contains(path, "?")
}

// projectKeys applies {k1,k2,...} object projection over v. If v is a list,
// each element's keys are reduced; if v is a single object, its keys are
// reduced; anything else passes through.
func projectKeys(v any, keys []string) any {
	switch t := v.(type) {
	case []any:
		out := make([]any, 0, len(t))
		for _, el := range t {
			if m, ok := el.(map[string]any); ok {
				out = append(out, pickKeys(m, keys))
			} else {
				out = append(out, el)
			}
		}
		return out
	case map[string]any:
		return pickKeys(t, keys)
	default:
		return v
	}
}

func pickKeys(m map[string]any, keys []string) map[string]any {
	out := make(map[string]any, len(keys))
	for _, k := range keys {
		if val, ok := m[k]; ok {
			out[k] = val
		}
	}
	return out
}

// envelopeRoots is the set of top-level keys that only appear on the
// DataForSEO envelope. A filter whose first path segment is one of these is
// clearly targeting the envelope shape, so we skip the implicit strip.
var envelopeRoots = map[string]bool{
	"tasks":          true,
	"tasks_count":    true,
	"tasks_error":    true,
	"status_code":    true,
	"status_message": true,
	"cost":           true,
	"time":           true,
	"version":        true,
}

// pathStartsWithItems is true when the filter's first segment is the literal
// key `items` (followed by `.`, `[`, or end). Used by applyFilter to alias
// a list-shaped root as {items: list} so the canonical `items[*]...` filter
// shape works on endpoints whose post-strip is a bare list.
func pathStartsWithItems(filter string) bool {
	s := strings.TrimSpace(filter)
	s = strings.TrimPrefix(s, "$")
	s = strings.TrimPrefix(s, ".")
	if !strings.HasPrefix(s, "items") {
		return false
	}
	rest := s[len("items"):]
	if rest == "" {
		return true
	}
	c := rest[0]
	return c == '.' || c == '['
}

// filterTargetsEnvelope returns true when the filter's leading identifier is
// one of envelopeRoots. The check is intentionally lexical — we don't parse
// the path, just peek at the first segment after any leading `$` / `.`.
func filterTargetsEnvelope(filter string) bool {
	s := strings.TrimSpace(filter)
	s = strings.TrimPrefix(s, "$")
	s = strings.TrimPrefix(s, ".")
	end := 0
	for end < len(s) {
		c := s[end]
		isAlpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
		isDigit := c >= '0' && c <= '9'
		if isAlpha || (end > 0 && isDigit) {
			end++
			continue
		}
		break
	}
	if end == 0 {
		return false
	}
	return envelopeRoots[s[:end]]
}

// perlRegexRe matches a Perl-style regex literal that follows ojg's `=~`
// operator: `=~/pattern/flags`. The pattern body accepts `\x`-style escapes
// (including `\/` for an embedded slash). Flags are any combination of g/i/m/s/x.
var perlRegexRe = regexp.MustCompile(`=~\s*/((?:\\.|[^/\\])*)/([gimsx]*)`)

// rewritePerlRegex translates Perl-style regex literals (`=~/pattern/i`) into
// the ojg-native form `=~ "(?i)pattern"`. ojg's parser rejects the `/.../flags`
// shape outright, but it's the form LLMs reach for first. Supported flags map
// to Go's inline (?…) syntax: i/s/m/x. The `g` flag is silently dropped — it
// has no meaning inside a JSONPath predicate.
func rewritePerlRegex(filter string) string {
	return perlRegexRe.ReplaceAllStringFunc(filter, func(match string) string {
		sub := perlRegexRe.FindStringSubmatch(match)
		pattern, flags := sub[1], sub[2]
		// `\/` inside the literal is a Perl-only escape; the underlying regex
		// engine sees a bare slash. Strip it before re-emission.
		pattern = strings.ReplaceAll(pattern, `\/`, `/`)
		var inline []byte
		for i := 0; i < len(flags); i++ {
			switch flags[i] {
			case 'i', 's', 'm', 'x':
				inline = append(inline, flags[i])
			}
		}
		var sb strings.Builder
		sb.WriteString(`=~ "`)
		if len(inline) > 0 {
			sb.WriteString(`(?`)
			sb.Write(inline)
			sb.WriteString(`)`)
		}
		// Escape backslashes and quotes so the result is a valid double-quoted
		// string literal for ojg to parse back into the original pattern.
		for _, r := range pattern {
			switch r {
			case '\\':
				sb.WriteString(`\\`)
			case '"':
				sb.WriteString(`\"`)
			default:
				sb.WriteRune(r)
			}
		}
		sb.WriteString(`"`)
		return sb.String()
	})
}

// applyDefaultFields projects DefaultFields over a list-of-objects root. If
// the root isn't a list of objects the call is a silent no-op per the package
// doc: curation is opportunistic.
func applyDefaultFields(v any, fields []string) any {
	list, ok := v.([]any)
	if !ok {
		return v
	}
	// Only act when at least one element is an object — otherwise we'd replace
	// e.g. a list of strings with a list of empty maps.
	anyObj := false
	for _, el := range list {
		if _, ok := el.(map[string]any); ok {
			anyObj = true
			break
		}
	}
	if !anyObj {
		return v
	}
	out := make([]any, 0, len(list))
	for _, el := range list {
		if m, ok := el.(map[string]any); ok {
			out = append(out, pickKeys(m, fields))
		} else {
			out = append(out, el)
		}
	}
	return out
}

// summaryEnvelopeKeys are the envelope-level aggregates --summary keeps.
// Anything else at the top level is dropped (per FR-015 "skim").
var summaryEnvelopeKeys = []string{
	"status_code",
	"status_message",
	"time",
	"cost",
	"tasks_count",
	"tasks_error",
	"version",
}

// summaryResultScalarKinds are the JSON kinds we treat as "aggregate fields"
// to keep on the inner result[0] object. Anything not in this set (objects,
// arrays of complex types) is dropped unless it's the canonical list field
// (which gets count + first N items).
//
// json.Number is included so totals like se_results_count survive intact.

// applySummary implements FR-015. It expects an envelope-shaped value (i.e.
// the parsed raw response) and returns a slim object containing:
//   - the envelope's aggregate fields if present (status_code, status_message,
//     time, cost, tasks_count, tasks_error, version);
//   - tasks[0].result[0]'s scalar/aggregate fields (numbers, strings, bools);
//   - for any list-typed value on tasks[0].result[0], a {count, items} sub-
//     object holding the first `limit` items (limit<=0 keeps all).
//
// Anything else (deeply nested objects on result[0], multi-task envelopes
// beyond the first task, etc.) is dropped. Non-envelope inputs are returned
// unchanged so --summary on a plain list/object is a soft no-op.
func applySummary(v any, limit int) any {
	root, ok := v.(map[string]any)
	if !ok {
		return v
	}
	if !looksLikeEnvelope(root) {
		return v
	}

	out := make(map[string]any)
	for _, k := range summaryEnvelopeKeys {
		if val, ok := root[k]; ok {
			out[k] = val
		}
	}

	tasksAny, _ := root["tasks"].([]any)
	if len(tasksAny) == 0 {
		return out
	}
	task0, ok := tasksAny[0].(map[string]any)
	if !ok {
		return out
	}
	resultAny, _ := task0["result"].([]any)
	if len(resultAny) == 0 {
		return out
	}
	r0, ok := resultAny[0].(map[string]any)
	if !ok {
		// Non-object result element — surface it raw so we don't silently drop.
		out["result"] = resultAny[0]
		return out
	}

	for k, val := range r0 {
		switch tv := val.(type) {
		case []any:
			out[k] = summarizeList(tv, limit)
		case map[string]any:
			// Nested objects are dropped per spec ("skim"); keep only their
			// presence implicitly via aggregate fields elsewhere.
			continue
		default:
			// Scalar — keep as-is (json.Number, string, bool, nil all pass).
			out[k] = tv
		}
	}
	return out
}

// summarizeList returns {count, items} for a list value, where items is the
// first limit entries (or all entries if limit<=0).
func summarizeList(list []any, limit int) map[string]any {
	count := len(list)
	items := list
	if limit > 0 && count > limit {
		items = list[:limit]
	}
	return map[string]any{
		"count": count,
		"items": items,
	}
}

// applyLimit truncates a list root to n. n<=0 means no limit. Non-list roots
// are unchanged (FR-014: "never drops nested items").
func applyLimit(v any, n int) any {
	if n <= 0 {
		return v
	}
	list, ok := v.([]any)
	if !ok || len(list) <= n {
		return v
	}
	return list[:n]
}

// encode dispatches to the right format encoder. Unknown formats yield
// errs.NewUsage (exit 1) per FR-045.
func encode(v any, fmtName string) ([]byte, error) {
	switch strings.ToLower(strings.TrimSpace(fmtName)) {
	case "", "toon":
		return format.EncodeTOON(v)
	case "json":
		return format.EncodeJSON(v)
	case "table":
		out, err := format.EncodeTable(v)
		if err != nil {
			// Spec fallback: table → json when shape isn't tabular.
			return format.EncodeJSON(v)
		}
		return out, nil
	default:
		return nil, errs.NewUsage(fmt.Sprintf("unknown --format: %q (must be toon|json|table)", fmtName))
	}
}
