package openapigen

import (
	"strings"

	"github.com/KLIXPERT-io/dataforseo-cli/internal/registry"
)

// CuratedKey identifies an existing entry across regenerations. We key on
// path + method because the spec can rename operationIds without changing the
// wire path, and a single path can host both GET and POST in rare cases.
type CuratedKey struct {
	Path   string
	Method string
}

// KeyOf normalizes path/method into a CuratedKey. Path is lowercased and
// stripped of any leading "/v3/" so OpenAPI-derived keys match registry-
// derived ones. Method is uppercased.
func KeyOf(path, method string) CuratedKey {
	p := strings.TrimSpace(path)
	p = strings.TrimPrefix(p, "/")
	p = strings.TrimPrefix(p, "v3/")
	p = strings.ToLower(strings.TrimSuffix(p, "/"))
	return CuratedKey{Path: p, Method: strings.ToUpper(strings.TrimSpace(method))}
}

// Merge combines a freshly-generated entry with the curated entry already on
// disk (if any) and returns the result that should be written back. The
// generated entry contributes structural fields (path, method, mode,
// task_get_path, derived flags). The curated entry contributes human-authored
// content the generator can't derive from the spec.
//
// Curated fields preserved verbatim when present on `prior`:
//   - HelpText        ("help_text")
//   - CreditCost      ("credit_cost")
//   - Example         ("example")
//   - DefaultFields   ("default_fields")
//   - Defaults        ("defaults")
//   - ResponseSample  ("response_sample")
//   - ResponseSampleRef ("response_sample_ref")
//   - TTLOverride     ("ttl_override")
//   - Description (curator overrides spec when set; spec is the fallback)
//   - Subcommand (curator overrides; the spec-derived subcommand can be
//     awkward — e.g. "task" vs "task-post" — and the curator's choice is the
//     CLI contract)
//
// Flag-level merge: per-flag help text, defaults, body_key/query_key, and the
// `short` shorthand are kept from `prior` when the same flag name still
// exists in the generated set. Flags only present in `prior` (not in
// `generated`) are dropped — they were either renamed in the spec or no
// longer exist. Flags only in `generated` are appended.
func Merge(prior, generated registry.Entry) registry.Entry {
	out := generated // start from fresh structural shell

	if prior.HelpText != "" {
		out.HelpText = prior.HelpText
	}
	if prior.CreditCost != "" {
		out.CreditCost = prior.CreditCost
	}
	if prior.Example != "" {
		out.Example = prior.Example
	}
	if len(prior.DefaultFields) > 0 {
		out.DefaultFields = prior.DefaultFields
	}
	if len(prior.Defaults) > 0 {
		out.Defaults = prior.Defaults
	}
	if prior.ResponseSample != "" {
		out.ResponseSample = prior.ResponseSample
	}
	if prior.ResponseSampleRef != "" {
		out.ResponseSampleRef = prior.ResponseSampleRef
	}
	if prior.TTLOverride != 0 {
		out.TTLOverride = prior.TTLOverride
	}
	if strings.TrimSpace(prior.Description) != "" {
		out.Description = prior.Description
	}
	if len(prior.Subcommand) > 0 {
		out.Subcommand = prior.Subcommand
	}
	if strings.TrimSpace(prior.Category) != "" {
		// The curator's category placement (e.g. "labs" vs the spec's
		// "dataforseo_labs") is authoritative — moving an entry between
		// files is an explicit reorganization, not a regeneration concern.
		out.Category = prior.Category
	}
	if strings.TrimSpace(prior.Mode) != "" {
		// Curator-overridden mode survives regeneration: a few endpoints
		// (notably OnPage task_post) submit a task but don't expose a
		// /task_get/{id} URL, so the registry deliberately marks them as
		// `live` even though the path ends in `task_post`. Spec inference
		// would flip them back without this carry-over.
		out.Mode = prior.Mode
	}

	out.Flags = mergeFlags(prior.Flags, generated.Flags)
	out.PathParams = mergePathParams(prior.PathParams, generated.PathParams)
	return out
}

// mergePathParams pairs path-params by Name (prior order wins for ones the
// generator still emits). Curator-authored Help survives across regenerations;
// Required follows the spec for the same reason `Required` on Flag does — the
// generator knows whether the bare-sibling collapse fired and is the source
// of truth for optionality.
func mergePathParams(prior, generated []registry.PathParam) []registry.PathParam {
	if len(prior) == 0 {
		return generated
	}
	priorByName := make(map[string]registry.PathParam, len(prior))
	for _, p := range prior {
		priorByName[p.Name] = p
	}
	out := make([]registry.PathParam, 0, len(generated))
	seen := make(map[string]struct{}, len(generated))
	// First pass: walk prior order so curator reordering survives.
	for _, pp := range prior {
		idx := indexOfPathParam(generated, pp.Name)
		if idx < 0 {
			continue // dropped from spec
		}
		out = append(out, mergePathParam(pp, generated[idx]))
		seen[pp.Name] = struct{}{}
	}
	for _, gp := range generated {
		if _, ok := seen[gp.Name]; ok {
			continue
		}
		if pp, ok := priorByName[gp.Name]; ok {
			out = append(out, mergePathParam(pp, gp))
		} else {
			out = append(out, gp)
		}
	}
	return out
}

func mergePathParam(prior, generated registry.PathParam) registry.PathParam {
	out := generated
	if strings.TrimSpace(prior.Help) != "" {
		out.Help = prior.Help
	}
	return out
}

func indexOfPathParam(params []registry.PathParam, name string) int {
	for i, p := range params {
		if p.Name == name {
			return i
		}
	}
	return -1
}

// mergeFlags pairs flags by Name and, for each pair, lets curated values win
// for the human-authored bits while keeping the generator's view of type
// (since the spec is the source of truth for wire shape). New flags from the
// spec are appended at the end so existing ordering survives.
func mergeFlags(prior, generated []registry.Flag) []registry.Flag {
	priorByName := make(map[string]registry.Flag, len(prior))
	for _, f := range prior {
		priorByName[f.Name] = f
	}

	out := make([]registry.Flag, 0, len(generated))
	seen := make(map[string]struct{}, len(generated))

	// First pass: walk prior order, emit only those still present in generated.
	// This keeps hand-tuned flag ordering stable across regenerations.
	for _, pf := range prior {
		genIdx := indexOfFlag(generated, pf.Name)
		if genIdx < 0 {
			continue // flag dropped from spec
		}
		out = append(out, mergeFlag(pf, generated[genIdx]))
		seen[pf.Name] = struct{}{}
	}

	// Second pass: append flags new to generated.
	for _, gf := range generated {
		if _, ok := seen[gf.Name]; ok {
			continue
		}
		// Carry over any matching prior entry (handles the rare case where a
		// flag exists in prior but was reordered out by the first pass —
		// shouldn't happen given indexOfFlag, but defensive).
		if pf, ok := priorByName[gf.Name]; ok {
			out = append(out, mergeFlag(pf, gf))
		} else {
			out = append(out, gf)
		}
	}
	return out
}

func mergeFlag(prior, generated registry.Flag) registry.Flag {
	out := generated
	if prior.Short != "" {
		out.Short = prior.Short
	}
	if strings.TrimSpace(prior.Help) != "" {
		out.Help = prior.Help
	}
	if prior.BodyKey != "" {
		out.BodyKey = prior.BodyKey
	}
	if prior.QueryKey != "" {
		out.QueryKey = prior.QueryKey
	}
	if prior.Default != nil {
		out.Default = prior.Default
	}
	// `Required` follows the spec — if the API marks something required and
	// the curator disagrees, the spec wins (avoids producing flags that
	// silently 400 on the server).
	return out
}

func indexOfFlag(flags []registry.Flag, name string) int {
	for i, f := range flags {
		if f.Name == name {
			return i
		}
	}
	return -1
}

// mergeSiblingPathParamEntries collapses (bare, parameterised) sibling pairs
// into a single entry. The trigger is two entries that share Category +
// Subcommand + Method, where one has zero PathParams (the bare endpoint) and
// the other has one or more PathParams whose path equals the bare path plus
// `/{<param>}` trailing segments.
//
// On match:
//   - The parameterised entry's Path (with `{...}` intact) wins.
//   - Every PathParam is forced to Required: false — the bare variant proves
//     in practice that the API accepts the call without the param.
//   - The bare entry's Description / HelpText carry over when richer than
//     the parameterised entry's.
//   - The bare entry is dropped from the output.
//
// Groups with >2 members or other shapes (two bare, two parameterised, etc.)
// are left untouched so the regular per-entry pipeline handles them.
func mergeSiblingPathParamEntries(entries []registry.Entry) []registry.Entry {
	// Group by (category, joined-subcommand, method). Subcommand already has
	// path-param segments stripped by Categorize, so bare and parameterised
	// siblings collide here naturally.
	type groupKey struct {
		cat    string
		sub    string
		method string
	}
	groups := make(map[groupKey][]int, len(entries))
	for i, e := range entries {
		k := groupKey{
			cat:    e.Category,
			sub:    strings.Join(e.Subcommand, "/"),
			method: e.Method,
		}
		groups[k] = append(groups[k], i)
	}

	drop := make(map[int]bool)
	for _, idxs := range groups {
		if len(idxs) != 2 {
			continue
		}
		a, b := entries[idxs[0]], entries[idxs[1]]
		var bareIdx, paramIdx int
		switch {
		case len(a.PathParams) == 0 && len(b.PathParams) > 0:
			bareIdx, paramIdx = idxs[0], idxs[1]
		case len(b.PathParams) == 0 && len(a.PathParams) > 0:
			bareIdx, paramIdx = idxs[1], idxs[0]
		default:
			// Both bare or both parameterised — not the merge case.
			continue
		}

		bare := entries[bareIdx]
		param := entries[paramIdx]

		// Sanity: parameterised path must extend the bare path with `/{...}`
		// trailing segments. If not, the two entries probably share a
		// subcommand by coincidence (e.g. unrelated GET vs POST sharing a
		// path-param flavor) and we leave both alone.
		if !pathExtendsWithParams(bare.Path, param.Path, param.PathParams) {
			continue
		}

		// Force every path-param optional — the bare sibling is direct proof.
		for i := range param.PathParams {
			param.PathParams[i].Required = false
		}

		// Carry over richer human-facing fields from the bare sibling when
		// the parameterised entry's are empty/shorter.
		if strings.TrimSpace(param.Description) == "" ||
			len(strings.TrimSpace(bare.Description)) > len(strings.TrimSpace(param.Description)) {
			if strings.TrimSpace(bare.Description) != "" {
				param.Description = bare.Description
			}
		}
		if strings.TrimSpace(param.HelpText) == "" && strings.TrimSpace(bare.HelpText) != "" {
			param.HelpText = bare.HelpText
		}

		entries[paramIdx] = param
		drop[bareIdx] = true
	}

	if len(drop) == 0 {
		return entries
	}
	out := make([]registry.Entry, 0, len(entries)-len(drop))
	for i, e := range entries {
		if drop[i] {
			continue
		}
		out = append(out, e)
	}
	return out
}

// pathExtendsWithParams reports whether `param` is `bare` followed by one
// `/{p}` segment per declared path-param (in some order — but typically the
// declared order). It accepts either order because OpenAPI doesn't always
// emit `parameters` in placeholder-positional order.
func pathExtendsWithParams(bare, param string, params []registry.PathParam) bool {
	if !strings.HasPrefix(param, bare+"/") {
		return false
	}
	tail := strings.TrimPrefix(param, bare+"/")
	tailSegs := strings.Split(tail, "/")
	if len(tailSegs) != len(params) {
		return false
	}
	want := make(map[string]int, len(params))
	for _, p := range params {
		want["{"+p.Name+"}"]++
	}
	for _, s := range tailSegs {
		if want[s] == 0 {
			return false
		}
		want[s]--
	}
	return true
}
