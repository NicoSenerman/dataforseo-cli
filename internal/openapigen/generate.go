package openapigen

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/KLIXPERT-io/dataforseo-cli/internal/registry"
	"gopkg.in/yaml.v3"
)

// Options configures one generator run.
type Options struct {
	// Spec is a local file path or http(s) URL pointing at the upstream
	// OpenAPI YAML. If empty, DefaultSpecURL is used.
	Spec string
	// OutDir is the registry directory to merge into. Defaults to "registry".
	OutDir string
	// DryRun, when true, prints what would change but does not write any files.
	DryRun bool
	// Stdout receives progress and dry-run output (defaults to os.Stdout).
	Stdout io.Writer
	// Stderr receives warnings (defaults to os.Stderr).
	Stderr io.Writer
	// HTTPClient is used to fetch http(s) specs. Defaults to a sensible
	// 60-second-timeout client.
	HTTPClient *http.Client
}

// DefaultSpecURL is the upstream pinned source per PRD §14.
const DefaultSpecURL = "https://raw.githubusercontent.com/dataforseo/OpenApiDocumentation/refs/heads/master/openapi_specification.yaml"

// Run executes a full regeneration: load the spec, derive entries, merge each
// into the corresponding registry/<category>.yaml (or print the diff in dry-
// run mode), and report a summary on Stdout. Returns the number of entries
// processed plus any error.
func Run(ctx context.Context, opts Options) (int, error) {
	if opts.Stdout == nil {
		opts.Stdout = os.Stdout
	}
	if opts.Stderr == nil {
		opts.Stderr = os.Stderr
	}
	if opts.OutDir == "" {
		opts.OutDir = "registry"
	}
	if opts.Spec == "" {
		opts.Spec = DefaultSpecURL
	}

	specBytes, err := loadSpecBytes(ctx, opts.Spec, opts.HTTPClient)
	if err != nil {
		return 0, fmt.Errorf("load spec: %w", err)
	}

	doc, err := parseSpec(specBytes)
	if err != nil {
		return 0, fmt.Errorf("parse spec: %w", err)
	}

	entries := extractEntries(doc)
	if len(entries) == 0 {
		return 0, fmt.Errorf("no operations extracted from spec %q (empty paths?)", opts.Spec)
	}

	// Group by category file.
	byCategory := groupByCategory(entries)

	// Read existing registry files, merge, write (or dry-run).
	totalNew, totalUpdated, totalKept := 0, 0, 0
	categories := make([]string, 0, len(byCategory))
	for c := range byCategory {
		categories = append(categories, c)
	}
	sort.Strings(categories)

	for _, cat := range categories {
		filePath := filepath.Join(opts.OutDir, cat+".yaml")
		prior, perr := readRegistryFile(filePath)
		if perr != nil {
			return 0, fmt.Errorf("read %s: %w", filePath, perr)
		}
		merged, stats := mergeIntoFile(prior, byCategory[cat])
		totalNew += stats.added
		totalUpdated += stats.updated
		totalKept += stats.kept

		out, werr := encodeRegistryFile(merged, prior.HeaderComment)
		if werr != nil {
			return 0, fmt.Errorf("encode %s: %w", filePath, werr)
		}

		if opts.DryRun {
			fmt.Fprintf(opts.Stdout,
				"--- DRY RUN: %s (added=%d updated=%d kept=%d) ---\n",
				filePath, stats.added, stats.updated, stats.kept)
			continue
		}

		if werr := writeRegistryFile(filePath, out); werr != nil {
			return 0, fmt.Errorf("write %s: %w", filePath, werr)
		}
		fmt.Fprintf(opts.Stdout,
			"%s: added=%d updated=%d kept=%d (total=%d)\n",
			filePath, stats.added, stats.updated, stats.kept, len(merged))
	}

	fmt.Fprintf(opts.Stdout,
		"openapigen: %d operations across %d categories (added=%d updated=%d kept=%d)\n",
		len(entries), len(categories), totalNew, totalUpdated, totalKept)
	return len(entries), nil
}

// loadSpecBytes reads the spec from disk or fetches it over HTTP/HTTPS. URLs
// are detected by scheme prefix; everything else is treated as a path.
func loadSpecBytes(ctx context.Context, src string, client *http.Client) ([]byte, error) {
	if strings.HasPrefix(src, "http://") || strings.HasPrefix(src, "https://") {
		if client == nil {
			client = &http.Client{Timeout: 60 * time.Second}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, src, nil)
		if err != nil {
			return nil, err
		}
		resp, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		if resp.StatusCode/100 != 2 {
			return nil, fmt.Errorf("HTTP %d from %s", resp.StatusCode, src)
		}
		return io.ReadAll(resp.Body)
	}
	return os.ReadFile(src)
}

// parseSpec unmarshals the OpenAPI YAML. We don't validate the openapi
// version field — older 3.0.x and newer 3.1.x both work for our purposes.
func parseSpec(data []byte) (*openAPIDoc, error) {
	var doc openAPIDoc
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	if len(doc.Paths) == 0 {
		return nil, fmt.Errorf("spec has no paths")
	}
	return &doc, nil
}

// extractEntries flattens the spec's path map into a slice of registry
// entries. Each (path, method) pair becomes one entry. task_get/{id}
// retrieval URLs are skipped — they're surfaced via the corresponding
// task_post entry's task_get_path. Other path-parameter endpoints (e.g.
// `serp/google/locations/{country}`) are kept; the synthesizer substitutes
// the placeholder at request time.
//
// After per-path expansion the bare/parameterised sibling pass collapses
// pairs like (`serp/google/locations`, `serp/google/locations/{country}`)
// into a single entry where the path-param is optional.
func extractEntries(doc *openAPIDoc) []registry.Entry {
	// First, snapshot all known paths into a set for task_get lookups.
	allPaths := make(map[string]struct{}, len(doc.Paths))
	for p := range doc.Paths {
		allPaths[normalizeKey(p)] = struct{}{}
	}

	pathKeys := make([]string, 0, len(doc.Paths))
	for k := range doc.Paths {
		pathKeys = append(pathKeys, k)
	}
	sort.Strings(pathKeys)

	out := make([]registry.Entry, 0, len(doc.Paths))
	for _, rawPath := range pathKeys {
		p := normalizeKey(rawPath)
		if isTaskGetPath(p) {
			// Surfaced indirectly via FindTaskGetPath.
			continue
		}
		item := doc.Paths[rawPath]
		ops := []struct {
			method string
			op     *openAPIOperation
		}{
			{"GET", item.Get},
			{"POST", item.Post},
			{"PUT", item.Put},
			{"DELETE", item.Delete},
		}
		for _, mo := range ops {
			if mo.op == nil || mo.op.Deprecated {
				continue
			}
			out = append(out, buildEntry(p, mo.method, mo.op, doc.Components.Schemas, allPaths))
		}
	}

	// Sibling-pair merge: when both a bare path and a `<bare>/{param}`
	// variant exist for the same method, collapse to one entry whose path
	// keeps the placeholder and whose path-param is marked optional.
	out = mergeSiblingPathParamEntries(out)

	return out
}

// isTaskGetPath returns true for paths shaped like
// "<base>/task_get/<variant>/{id}". These are paired with task_post entries
// and don't get their own registry shells (the synthesizer assembles the URL
// at runtime from task_get_path + id).
func isTaskGetPath(p string) bool {
	segs := strings.Split(p, "/")
	if len(segs) < 3 {
		return false
	}
	// Must end in "/{id}" (or similar param), and contain "task_get" somewhere.
	if !isPathParam(segs[len(segs)-1]) {
		return false
	}
	for _, s := range segs {
		if s == "task_get" {
			return true
		}
	}
	return false
}

func buildEntry(path, method string, op *openAPIOperation, schemas map[string]*openAPISchema, allPaths map[string]struct{}) registry.Entry {
	cat, sub := Categorize(path)
	mode := registry.ModeLive
	taskGet := ""
	if IsTaskPost(path) {
		if got := FindTaskGetPath(path, allPaths); got != "" {
			mode = registry.ModeTask
			taskGet = got
		}
		// Else: fall back to live mode. Some categories (e.g., on_page) submit
		// via /task_post but don't expose a /task_get/{id} pair — results are
		// retrieved through purpose-built endpoints. Leaving these as live
		// keeps them invocable; the curator can re-tag once a wait/poll story
		// is hand-curated.
	}

	desc := strings.TrimSpace(op.Summary)
	if desc == "" {
		desc = trimDesc(op.Description)
	}

	pp := derivePathParams(op)
	// Rewrite path placeholders to the kebab-cased name when they differ from
	// the spec name (e.g. {shop_ad_aclk} → {shop-ad-aclk}). Keeping the
	// placeholder name byte-identical to PathParam.Name lets the synthesizer
	// substitute by simple strings.Replace at request time.
	for _, p := range pp {
		if !strings.Contains(path, "{"+p.Name+"}") {
			// Find the spec-name placeholder and rewrite it. We only land
			// here when kebab() actually changed the name, so a snake_case
			// counterpart must exist.
			specName := strings.ReplaceAll(p.Name, "-", "_")
			path = strings.ReplaceAll(path, "{"+specName+"}", "{"+p.Name+"}")
		}
	}

	return registry.Entry{
		Category:    cat,
		Subcommand:  sub,
		Path:        path,
		Method:      method,
		Mode:        mode,
		TaskGetPath: taskGet,
		Description: desc,
		Flags:       deriveFlags(op, schemas, method),
		PathParams:  pp,
	}
}

// derivePathParams maps OpenAPI parameters with `in: path` onto registry
// PathParam structs. The placeholder name in Entry.Path matches the spec
// name verbatim (DataForSEO already uses snake/lower-case identifiers like
// `{country}` and `{id}` that round-trip cleanly to kebab-case flag names).
// We preserve `Required` from the spec on the per-path level; the
// sibling-pair merge later may force it back to false when a bare endpoint
// proves the param optional in practice.
func derivePathParams(op *openAPIOperation) []registry.PathParam {
	if op == nil {
		return nil
	}
	out := make([]registry.PathParam, 0, len(op.Parameters))
	for _, p := range op.Parameters {
		if !strings.EqualFold(p.In, "path") {
			continue
		}
		out = append(out, registry.PathParam{
			Name:     kebab(p.Name),
			Required: p.Required,
			Help:     trimDesc(p.Description),
		})
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func groupByCategory(entries []registry.Entry) map[string][]registry.Entry {
	m := make(map[string][]registry.Entry)
	for _, e := range entries {
		m[e.Category] = append(m[e.Category], e)
	}
	return m
}

// mergeStats reports per-file change counts so dry-run/log output is useful.
type mergeStats struct {
	added   int // entries new to this file (no prior match)
	updated int // entries present in both, possibly with different structural fields
	kept    int // entries in prior with no spec match (preserved unchanged)
}

// mergeIntoFile takes a prior file's parsed contents and the freshly-derived
// entries for that category, returning the merged ordered list and stats.
//
// Order policy: prior entries are emitted first (in their existing order),
// then any new entries from the spec are appended. This makes regeneration
// diffs minimal — the curator's chosen layout sticks.
func mergeIntoFile(prior priorFile, generated []registry.Entry) ([]registry.Entry, mergeStats) {
	priorByKey := make(map[CuratedKey]registry.Entry, len(prior.Entries))
	for _, e := range prior.Entries {
		priorByKey[KeyOf(e.Path, e.Method)] = e
	}
	genByKey := make(map[CuratedKey]registry.Entry, len(generated))
	for _, e := range generated {
		genByKey[KeyOf(e.Path, e.Method)] = e
	}

	// supersededBare: bare prior entries that the generator has just
	// collapsed into a parameterised sibling. When the spec evolves to
	// expose a `<bare>/{param}` variant, the bare entry from a previous
	// regeneration would otherwise stick around as a permanent duplicate.
	// We drop it here AND attempt to lift its curated content (HelpText
	// etc.) onto the parameterised entry so curated text isn't lost.
	supersededBare := make(map[CuratedKey]registry.Entry)
	for k, ge := range genByKey {
		if len(ge.PathParams) == 0 {
			continue
		}
		barePath := stripTrailingPathParams(ge.Path, ge.PathParams)
		if barePath == "" || barePath == ge.Path {
			continue
		}
		bareKey := CuratedKey{Path: strings.ToLower(barePath), Method: k.Method}
		if pe, ok := priorByKey[bareKey]; ok {
			supersededBare[bareKey] = pe
		}
	}

	var stats mergeStats
	out := make([]registry.Entry, 0, len(prior.Entries)+len(generated))
	seenGen := make(map[CuratedKey]struct{}, len(generated))

	for _, pe := range prior.Entries {
		k := KeyOf(pe.Path, pe.Method)
		if _, dropped := supersededBare[k]; dropped {
			// Bare entry collapsed into its parameterised sibling — skip.
			continue
		}
		if ge, ok := genByKey[k]; ok {
			out = append(out, Merge(pe, ge))
			seenGen[k] = struct{}{}
			stats.updated++
		} else {
			// Spec doesn't know about this entry — preserve as-is (e.g.
			// curated entries for endpoints not yet in OpenAPI).
			out = append(out, pe)
			stats.kept++
		}
	}

	// Append entries new to the spec, in deterministic order.
	keys := make([]string, 0, len(generated)-len(seenGen))
	for _, e := range generated {
		k := KeyOf(e.Path, e.Method)
		if _, ok := seenGen[k]; ok {
			continue
		}
		keys = append(keys, k.Path+"|"+k.Method)
	}
	sort.Strings(keys)
	for _, ks := range keys {
		parts := strings.SplitN(ks, "|", 2)
		k := CuratedKey{Path: parts[0], Method: parts[1]}
		ge := genByKey[k]
		// If this parameterised entry is collapsing a bare prior sibling,
		// inherit the bare's curated content so curators don't lose
		// hand-written help_text/credit_cost/etc when the spec gains a
		// `/{param}` flavor.
		if len(ge.PathParams) > 0 {
			barePath := stripTrailingPathParams(ge.Path, ge.PathParams)
			if barePath != "" && barePath != ge.Path {
				bareKey := CuratedKey{Path: strings.ToLower(barePath), Method: k.Method}
				if pe, ok := supersededBare[bareKey]; ok {
					ge = Merge(pe, ge)
				}
			}
		}
		out = append(out, ge)
		stats.added++
	}

	return out, stats
}

// stripTrailingPathParams removes the trailing `/{name}` segment for each
// declared PathParam from `path`, returning the bare path. Returns "" if the
// trailing structure doesn't match (defensive: the sibling-pair merge already
// guarantees the shape, but this is the inverse and we don't trust input).
func stripTrailingPathParams(path string, params []registry.PathParam) string {
	out := path
	for i := len(params) - 1; i >= 0; i-- {
		trailing := "/{" + params[i].Name + "}"
		if !strings.HasSuffix(out, trailing) {
			return ""
		}
		out = strings.TrimSuffix(out, trailing)
	}
	return out
}
