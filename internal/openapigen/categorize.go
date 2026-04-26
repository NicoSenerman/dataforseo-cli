package openapigen

import "strings"

// Categorize maps a DataForSEO v3 path (with or without leading "/v3/") to a
// registry category — i.e. the basename of the YAML file the entry should be
// written to (`registry/<category>.yaml`).
//
// Strategy: prefer the URL prefix over the OpenAPI tag, because the spec uses
// a single coarse tag per category ("Serp", "DataforseoLabs", etc.) and the
// path is the canonical hierarchy DataForSEO publishes. We collapse the labs
// prefix down to "labs" to match the file already in /registry, and fall back
// to "misc" when nothing matches (a deliberate footgun: the writer flags
// "misc" entries during dry-run so the curator notices new categories).
//
// Subcommand derivation: drop the category segment, drop trailing "/{id}"
// path parameters, replace underscores with hyphens (kebab-case for cobra),
// and (for task_post / task_get tails) collapse to the canonical short name.
// Example transforms (all input paths shown without the leading /v3 prefix):
//
//	serp/google/organic/live/regular            -> serp + [google, organic, live]
//	serp/google/organic/task_post               -> serp + [google, organic, task]
//	serp/google/organic/task_get/advanced/{id}  -> serp + [google, organic, task-get, advanced]
//	dataforseo_labs/google/keyword_overview/live -> labs + [google, keyword-overview, live]
//	backlinks/summary/live                       -> backlinks + [summary, live]
func Categorize(path string) (category string, subcommand []string) {
	segs := splitPath(path)
	if len(segs) == 0 {
		return "misc", nil
	}

	// Translate the leading segment to a category alias.
	head := segs[0]
	rest := segs[1:]
	switch head {
	case "dataforseo_labs":
		category = "labs"
	case "ai_optimization":
		category = "ai-opt"
	case "domain_analytics":
		category = "domain-analytics"
	case "content_analysis":
		category = "content-analysis"
	case "business_data":
		category = "business-data"
	case "merchant":
		category = "merchant"
	case "app_data":
		category = "app-data"
	case "keywords_data":
		category = "keywords-data"
	case "on_page":
		category = "onpage"
	case "appendix":
		category = "appendix"
	case "backlinks":
		category = "backlinks"
	case "serp":
		category = "serp"
	default:
		// Unknown top-level: keep as-is (kebab-cased) and flag via "misc"
		// indirection so callers can decide what to do.
		category = strings.ReplaceAll(head, "_", "-")
		if category == "" {
			category = "misc"
		}
	}

	// Build subcommand from the remaining segments. We drop {id}-style
	// path-param segments because they're not invocation segments — they're
	// arguments to a task_get URL the synthesizer assembles itself.
	for _, s := range rest {
		if isPathParam(s) {
			continue
		}
		// Special handling: collapse `task_post` → `task` so the synthesized
		// cobra subcommand reads `dfseo serp google organic task`. The
		// task_get_path field on the Entry stores the matching retrieval URL.
		if s == "task_post" {
			subcommand = append(subcommand, "task")
			continue
		}
		// `task_get` is preserved (kebab-cased) because some categories expose
		// retrieval-only routes without a paired post (rare, but possible).
		subcommand = append(subcommand, kebab(s))
	}

	return category, subcommand
}

// IsTaskPost reports whether the given v3 path looks like a task_post
// submission endpoint. The generator uses this to set Entry.Mode = "task" and
// to look up the corresponding task_get path.
func IsTaskPost(path string) bool {
	segs := splitPath(path)
	if len(segs) == 0 {
		return false
	}
	return segs[len(segs)-1] == "task_post"
}

// FindTaskGetPath, given a task_post path and the full set of paths in the
// spec, returns the most likely task_get retrieval path. DataForSEO's
// convention is `<base>/task_get/<variant>/{id}` where <variant> is one of
// `advanced`, `regular`, `html`, etc. We prefer `advanced` (richer payload),
// then `regular`, then the first match. The returned path strips the trailing
// `/{id}` so the synthesizer can append the id at runtime.
//
// Returns "" when no matching task_get path exists in the spec.
func FindTaskGetPath(taskPostPath string, allPaths map[string]struct{}) string {
	if !IsTaskPost(taskPostPath) {
		return ""
	}
	segs := splitPath(taskPostPath)
	base := strings.Join(segs[:len(segs)-1], "/") // drop "task_post"

	// Preferred variants in order. We probe each candidate against the
	// supplied path set so the generator stays robust to spec churn.
	for _, variant := range []string{"advanced", "regular", "html"} {
		candidate := base + "/task_get/" + variant + "/{id}"
		if _, ok := allPaths[normalizeKey(candidate)]; ok {
			return base + "/task_get/" + variant
		}
	}

	// Fallback: scan for any "<base>/task_get/<x>/{id}" entry.
	prefix := base + "/task_get/"
	for p := range allPaths {
		if strings.HasPrefix(p, prefix) && strings.HasSuffix(p, "/{id}") {
			return strings.TrimSuffix(p, "/{id}")
		}
	}
	return ""
}

// splitPath strips a leading "/v3/" (or "/") and returns segments. Returns nil
// for empty / malformed inputs.
func splitPath(p string) []string {
	p = strings.TrimSpace(p)
	p = strings.TrimPrefix(p, "/")
	p = strings.TrimPrefix(p, "v3/")
	p = strings.TrimSuffix(p, "/")
	if p == "" {
		return nil
	}
	parts := strings.Split(p, "/")
	out := parts[:0]
	for _, s := range parts {
		if s == "" {
			continue
		}
		out = append(out, s)
	}
	return out
}

// normalizeKey returns a path stripped of the optional /v3/ prefix so we can
// compare keys consistently regardless of how the spec writer formatted them.
func normalizeKey(p string) string {
	return strings.Join(splitPath(p), "/")
}

// isPathParam reports whether a segment is an OpenAPI path parameter such as
// "{id}" or "{task_id}". These aren't part of the user-facing subcommand.
func isPathParam(s string) bool {
	return strings.HasPrefix(s, "{") && strings.HasSuffix(s, "}")
}

// hasPathParam reports whether the path contains any "{x}" segment. Used by
// the generator to filter out endpoints the synthesizer can't yet substitute
// path parameters for.
func hasPathParam(p string) bool {
	for _, s := range splitPath(p) {
		if isPathParam(s) {
			return true
		}
	}
	return false
}

// kebab converts snake_case to kebab-case. It leaves already-kebab segments
// untouched and is safe on empty input.
func kebab(s string) string {
	return strings.ReplaceAll(s, "_", "-")
}
