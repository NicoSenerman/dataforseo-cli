package registry

import (
	"fmt"
	"io/fs"
	"strings"

	"github.com/KLIXPERT-io/dataforseo-cli/internal/errs"
	registryfiles "github.com/KLIXPERT-io/dataforseo-cli/registry"
	"gopkg.in/yaml.v3"
)

// fileDoc is the YAML schema for a single *.yaml file inside /registry.
// A file may declare either a single `entry:` or a list `entries:`.
// Both forms are accepted; the loader concatenates into Registry.Entries.
type fileDoc struct {
	Entry   *Entry  `yaml:"entry"`
	Entries []Entry `yaml:"entries"`
}

// Load parses every embedded YAML file under /registry and returns a validated
// Registry. Invalid files (malformed YAML, duplicate paths, missing required
// fields, unknown mode) are surfaced as *errs.NewFS so main can emit them
// through the pipeline formatter and exit 7.
//
// An empty or comment-only registry (e.g. just the placeholder file) loads
// successfully with zero entries — the caller sees a Registry with no
// synthesized subcommands, which is the bootstrap state for MVP.
func Load() (*Registry, error) {
	return loadFrom(registryfiles.FS)
}

// loadFrom is the testable core. The fsys root must contain *.yaml files at
// its top level; referenced sample files may live at any relative path.
func loadFrom(fsys fs.FS) (*Registry, error) {
	reg := &Registry{}

	ents, err := fs.ReadDir(fsys, ".")
	if err != nil {
		return nil, errs.NewFS(fmt.Sprintf("registry: read embed root: %v", err))
	}

	seenPaths := make(map[string]string) // path -> filename that first declared it

	for _, e := range ents {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if !isYAML(name) {
			continue
		}
		data, rerr := fs.ReadFile(fsys, name)
		if rerr != nil {
			return nil, errs.NewFS(fmt.Sprintf("registry: read %s: %v", name, rerr))
		}
		// Skip empty / comment-only files without erroring. yaml.v3 would
		// happily yield a zero-value fileDoc on its own, but short-circuiting
		// here keeps the happy path obvious and means the placeholder file
		// never needs to become a real entry declaration.
		if isEffectivelyEmpty(data) {
			continue
		}

		var doc fileDoc
		if err := yaml.Unmarshal(data, &doc); err != nil {
			return nil, errs.NewFS(fmt.Sprintf("registry: parse %s: %v", name, err))
		}

		entries := doc.Entries
		if doc.Entry != nil {
			entries = append([]Entry{*doc.Entry}, entries...)
		}

		for i := range entries {
			entry := entries[i]
			if err := validateEntry(&entry, name); err != nil {
				return nil, err
			}
			if prior, dup := seenPaths[entry.Path]; dup {
				return nil, errs.NewFS(fmt.Sprintf(
					"registry: duplicate path %q in %s (previously declared in %s)",
					entry.Path, name, prior))
			}
			seenPaths[entry.Path] = name

			// Resolve sample refs against the embed FS. If both inline and
			// ref are present, inline wins — mirroring "flag beats config".
			if entry.ResponseSample == "" && entry.ResponseSampleRef != "" {
				buf, rerr := fs.ReadFile(fsys, entry.ResponseSampleRef)
				if rerr != nil {
					return nil, errs.NewFS(fmt.Sprintf(
						"registry: sample ref %q (entry %s) not found: %v",
						entry.ResponseSampleRef, entry.Path, rerr))
				}
				entry.ResponseSample = string(buf)
			}

			reg.Entries = append(reg.Entries, entry)
		}
	}

	return reg, nil
}

// validateEntry fills in defaults and enforces the schema contract. Returns
// a *errs.Error so the caller can exit(7) cleanly.
func validateEntry(e *Entry, filename string) error {
	if strings.TrimSpace(e.Path) == "" {
		return errs.NewFS(fmt.Sprintf("registry: entry in %s is missing required `path`", filename))
	}
	if strings.TrimSpace(e.Category) == "" {
		return errs.NewFS(fmt.Sprintf("registry: entry %q in %s is missing required `category`", e.Path, filename))
	}
	if len(e.Subcommand) == 0 {
		return errs.NewFS(fmt.Sprintf("registry: entry %q in %s must declare at least one subcommand segment", e.Path, filename))
	}

	// Normalize method.
	m := strings.ToUpper(strings.TrimSpace(e.Method))
	switch m {
	case "GET", "POST":
		e.Method = m
	case "":
		return errs.NewFS(fmt.Sprintf("registry: entry %q in %s missing `method` (GET or POST)", e.Path, filename))
	default:
		return errs.NewFS(fmt.Sprintf("registry: entry %q in %s has invalid method %q (want GET or POST)", e.Path, filename, e.Method))
	}

	// Normalize mode.
	mode := strings.ToLower(strings.TrimSpace(e.Mode))
	switch mode {
	case ModeLive, ModeTask:
		e.Mode = mode
	case "":
		return errs.NewFS(fmt.Sprintf("registry: entry %q in %s missing `mode` (live or task)", e.Path, filename))
	default:
		return errs.NewFS(fmt.Sprintf("registry: entry %q in %s has invalid mode %q (want live or task)", e.Path, filename, e.Mode))
	}

	// Task-mode entries need a task_get_path so submission can persist
	// where the result will eventually be fetched and `--wait` knows where
	// to poll. Live-mode entries ignore this field but we still trim it.
	e.TaskGetPath = strings.TrimSpace(e.TaskGetPath)
	if e.Mode == ModeTask && e.TaskGetPath == "" {
		return errs.NewFS(fmt.Sprintf(
			"registry: entry %q in %s is task-mode but missing required `task_get_path`",
			e.Path, filename))
	}
	if strings.HasPrefix(e.TaskGetPath, "/") {
		return errs.NewFS(fmt.Sprintf(
			"registry: entry %q in %s has invalid `task_get_path` %q (must not start with '/')",
			e.Path, filename, e.TaskGetPath))
	}

	// Flag-level validation: name required, type must be recognized.
	seenFlags := make(map[string]struct{})
	batchCount := 0
	for i, f := range e.Flags {
		if strings.TrimSpace(f.Name) == "" {
			return errs.NewFS(fmt.Sprintf("registry: entry %q flag #%d in %s is missing required `name`", e.Path, i, filename))
		}
		if _, dup := seenFlags[f.Name]; dup {
			return errs.NewFS(fmt.Sprintf("registry: entry %q in %s declares flag %q twice", e.Path, filename, f.Name))
		}
		seenFlags[f.Name] = struct{}{}
		switch strings.ToLower(strings.TrimSpace(f.Type)) {
		case "string", "int", "bool", "stringslice", "duration":
			t := strings.ToLower(f.Type)
			if t == "stringslice" {
				t = "stringSlice"
			}
			e.Flags[i].Type = t
		case "":
			// Default to string if unspecified — the most forgiving type.
			e.Flags[i].Type = "string"
		default:
			return errs.NewFS(fmt.Sprintf(
				"registry: entry %q flag %q in %s has unsupported type %q (want string|int|bool|stringSlice|duration)",
				e.Path, f.Name, filename, f.Type))
		}

		// Batch input flags (FR-028..FR-031) must be stringSlice — every
		// other type either can't model a list or has CLI semantics that
		// don't compose with --file/stdin parsing.
		if f.Batch {
			batchCount++
			if e.Flags[i].Type != "stringSlice" {
				return errs.NewFS(fmt.Sprintf(
					"registry: entry %q flag %q in %s is marked batch=true but type is %q (must be stringSlice)",
					e.Path, f.Name, filename, e.Flags[i].Type))
			}
			if f.BatchSize < 0 {
				return errs.NewFS(fmt.Sprintf(
					"registry: entry %q flag %q in %s has invalid batch_size %d (must be >= 0)",
					e.Path, f.Name, filename, f.BatchSize))
			}
		}
	}
	if batchCount > 1 {
		return errs.NewFS(fmt.Sprintf(
			"registry: entry %q in %s declares %d flags with batch=true (only one allowed per entry)",
			e.Path, filename, batchCount))
	}

	// Path-param-level validation: each declared param must have a non-empty
	// name AND a matching `{name}` placeholder somewhere in Path. The
	// synthesizer relies on a 1:1 mapping at request time, so a malformed
	// declaration here would silently turn into a literal "{country}" in
	// the URL — guaranteed 404.
	seenPathParams := make(map[string]struct{}, len(e.PathParams))
	for i, pp := range e.PathParams {
		name := strings.TrimSpace(pp.Name)
		if name == "" {
			return errs.NewFS(fmt.Sprintf(
				"registry: entry %q path_param #%d in %s is missing required `name`",
				e.Path, i, filename))
		}
		if _, dup := seenPathParams[name]; dup {
			return errs.NewFS(fmt.Sprintf(
				"registry: entry %q in %s declares path_param %q twice",
				e.Path, filename, name))
		}
		seenPathParams[name] = struct{}{}
		if !strings.Contains(e.Path, "{"+name+"}") {
			return errs.NewFS(fmt.Sprintf(
				"registry: entry %q in %s declares path_param %q but path is missing the {%s} placeholder",
				e.Path, filename, name, name))
		}
		// A flag with the same name would collide with the path-param flag
		// the synthesizer binds. Reject early so the conflict surfaces in
		// validate, not as a cobra panic at startup.
		if _, dup := seenFlags[name]; dup {
			return errs.NewFS(fmt.Sprintf(
				"registry: entry %q in %s has both a flag and a path_param named %q",
				e.Path, filename, name))
		}
		e.PathParams[i].Name = name
	}

	return nil
}

// isEffectivelyEmpty reports whether data contains only whitespace and
// YAML line comments. Lets us skip placeholder files cheaply.
func isEffectivelyEmpty(data []byte) bool {
	for _, line := range strings.Split(string(data), "\n") {
		t := strings.TrimSpace(line)
		if t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		return false
	}
	return true
}

// isYAML returns true if name ends in .yaml or .yml.
func isYAML(name string) bool {
	n := strings.ToLower(name)
	return strings.HasSuffix(n, ".yaml") || strings.HasSuffix(n, ".yml")
}
