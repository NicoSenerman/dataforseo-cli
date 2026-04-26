package openapigen

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/KLIXPERT-io/dataforseo-cli/internal/registry"
)

// SamplesOptions configures one gen-samples run. The runner is a thin
// wrapper over (a) optional sandbox call and (b) the OpenAPI extractor in
// sample.go — see PRD FR-033/FR-034.
type SamplesOptions struct {
	// RegistryDir is the directory of /registry/*.yaml files to read from.
	RegistryDir string
	// OutDir is where rewritten files land. Defaults to RegistryDir so an
	// in-place refresh is the common case; tests point it at TempDir.
	OutDir string
	// Spec is a local path or http(s) URL to the OpenAPI YAML used for the
	// fallback path.
	Spec string
	// Sandbox enables the live sandbox path. Off by default per PRD: the
	// path is implemented but inert without DFSEO_LOGIN/DFSEO_PASSWORD.
	Sandbox bool
	// DryRun reports per-file would-be counts and writes nothing.
	DryRun bool
	// Stdout receives progress output.
	Stdout io.Writer
	// Stderr receives warnings.
	Stderr io.Writer
	// HTTPClient for spec fetches over http(s).
	HTTPClient *http.Client
	// SandboxFetcher is the test seam for the live-sandbox path. Production
	// leaves this nil; the runner then no-ops the sandbox branch unless
	// credentials are present (deliberately conservative — see file header).
	SandboxFetcher func(ctx context.Context, e registry.Entry) ([]byte, error)
	// Now is a clock seam (unused today; reserved for future
	// "last-recorded-at" stamping).
	Now func() time.Time
}

// SamplesStats records per-file counters so the runner can emit a short
// report line after each YAML.
type SamplesStats struct {
	Examined  int // entries inspected
	Skipped   int // already had a hand-authored sample
	FromSpec  int // populated via OpenAPI extractor
	FromLive  int // populated via sandbox fetch
	Untouched int // neither source produced a sample (left empty)
}

// Add merges other into s. Used to roll per-file stats into a totals line.
func (s *SamplesStats) Add(other SamplesStats) {
	s.Examined += other.Examined
	s.Skipped += other.Skipped
	s.FromSpec += other.FromSpec
	s.FromLive += other.FromLive
	s.Untouched += other.Untouched
}

// RunSamples is the gen-samples entry point. Walks RegistryDir, populates
// each entry's empty response_sample using (a) sandbox or (b) the OpenAPI
// extractor, and writes the file back atomically (or skips writes in dry-
// run mode).
//
// Hand-authored samples (non-empty trimmed ResponseSample) are skipped — we
// never overwrite curated work. ResponseSampleRef is also a skip signal:
// the loader resolves it inline at startup, so leaving it alone is correct.
func RunSamples(ctx context.Context, opts SamplesOptions) (SamplesStats, error) {
	if opts.Stdout == nil {
		opts.Stdout = os.Stdout
	}
	if opts.Stderr == nil {
		opts.Stderr = os.Stderr
	}
	if opts.RegistryDir == "" {
		opts.RegistryDir = "registry"
	}
	if opts.OutDir == "" {
		opts.OutDir = opts.RegistryDir
	}

	// Load OpenAPI spec once.
	var doc *openAPIDoc
	if opts.Spec != "" {
		specBytes, err := loadSpecBytes(ctx, opts.Spec, opts.HTTPClient)
		if err != nil {
			return SamplesStats{}, fmt.Errorf("load spec: %w", err)
		}
		parsed, err := parseSpec(specBytes)
		if err != nil {
			return SamplesStats{}, fmt.Errorf("parse spec: %w", err)
		}
		doc = parsed
	}

	files, err := os.ReadDir(opts.RegistryDir)
	if err != nil {
		return SamplesStats{}, fmt.Errorf("read registry dir: %w", err)
	}

	// Sort for deterministic output.
	sort.Slice(files, func(i, j int) bool { return files[i].Name() < files[j].Name() })

	var totals SamplesStats
	for _, f := range files {
		if f.IsDir() {
			continue
		}
		name := f.Name()
		if !isYAMLName(name) {
			continue
		}
		path := filepath.Join(opts.RegistryDir, name)
		stats, perr := processFile(ctx, path, name, opts, doc)
		if perr != nil {
			return totals, fmt.Errorf("%s: %w", name, perr)
		}
		totals.Add(stats)
		fmt.Fprintf(opts.Stdout,
			"%s: examined=%d skipped=%d from_spec=%d from_live=%d untouched=%d\n",
			name, stats.Examined, stats.Skipped, stats.FromSpec, stats.FromLive, stats.Untouched)
	}
	mode := "wrote"
	if opts.DryRun {
		mode = "would-write"
	}
	fmt.Fprintf(opts.Stdout,
		"gen-samples: %s — examined=%d skipped=%d from_spec=%d from_live=%d untouched=%d\n",
		mode, totals.Examined, totals.Skipped, totals.FromSpec, totals.FromLive, totals.Untouched)
	return totals, nil
}

// processFile handles one /registry/<cat>.yaml: read, populate empties,
// either rewrite (or skip if dry-run / no changes).
func processFile(ctx context.Context, srcPath, name string, opts SamplesOptions, doc *openAPIDoc) (SamplesStats, error) {
	prior, err := readRegistryFile(srcPath)
	if err != nil {
		return SamplesStats{}, fmt.Errorf("read: %w", err)
	}

	var stats SamplesStats
	changed := false
	for i := range prior.Entries {
		stats.Examined++
		entry := &prior.Entries[i]
		// Curated inline sample wins forever — we promised never to clobber.
		if hasSample(entry) {
			stats.Skipped++
			continue
		}

		// (a) sandbox call (off by default; opt-in via --sandbox AND creds)
		if opts.Sandbox && opts.SandboxFetcher != nil {
			body, ferr := opts.SandboxFetcher(ctx, *entry)
			if ferr != nil {
				fmt.Fprintf(opts.Stderr,
					"warn: sandbox fetch %s %s: %v (falling back)\n",
					entry.Method, entry.Path, ferr)
			} else if len(bytes.TrimSpace(body)) > 0 {
				if pretty := prettifyJSONBytes(body); pretty != "" {
					entry.ResponseSample = TrimSampleEssentials(pretty)
					stats.FromLive++
					changed = true
					continue
				}
			}
		}

		// (b) OpenAPI fallback
		if doc != nil {
			if sample := ExtractResponseSample(doc, entry.Path, entry.Method); sample != "" {
				entry.ResponseSample = TrimSampleEssentials(sample)
				stats.FromSpec++
				changed = true
				continue
			}
		}

		stats.Untouched++
	}

	if !changed || opts.DryRun {
		return stats, nil
	}

	out, encErr := encodeRegistryFile(prior.Entries, prior.HeaderComment)
	if encErr != nil {
		return stats, fmt.Errorf("encode: %w", encErr)
	}

	dst := filepath.Join(opts.OutDir, name)
	if werr := writeRegistryFile(dst, out); werr != nil {
		return stats, fmt.Errorf("write %s: %w", dst, werr)
	}
	return stats, nil
}

// hasSample reports whether an entry already carries content the runner
// must not overwrite. Either an inline sample or a sample-ref counts.
func hasSample(e *registry.Entry) bool {
	if len(bytesNonSpace(e.ResponseSample)) > 0 {
		return true
	}
	if len(bytesNonSpace(e.ResponseSampleRef)) > 0 {
		return true
	}
	return false
}

// bytesNonSpace is a tiny helper that doesn't bring in `strings` just for a
// trim-and-len check. Keeps the import surface clean for tools binaries.
func bytesNonSpace(s string) []byte {
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' {
			continue
		}
		out = append(out, c)
	}
	return out
}

// isYAMLName reports whether a filename looks like a YAML file. Mirrors the
// runtime loader's helper so we don't accidentally mangle non-registry
// files in the same directory (e.g. a stray .md or .json).
func isYAMLName(name string) bool {
	n := strings.ToLower(name)
	return strings.HasSuffix(n, ".yaml") || strings.HasSuffix(n, ".yml")
}

// prettifyJSONBytes accepts a raw response body and re-emits it indented so
// it stores readably in YAML. Returns "" on parse failure so the caller
// falls through to the next source.
func prettifyJSONBytes(body []byte) string {
	var v any
	if err := json.Unmarshal(body, &v); err != nil {
		return ""
	}
	out, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return ""
	}
	s := string(out)
	if len(s) > 0 && s[len(s)-1] != '\n' {
		s += "\n"
	}
	return s
}
