// Package registry is the in-memory table of DataForSEO endpoints the CLI
// knows how to invoke. Entries are loaded from embedded YAML (FR-001) and
// synthesized into cobra subcommands at startup. Category items (SERP, Labs,
// Backlinks, etc.) plug in by editing /registry/*.yaml — no per-endpoint Go
// code required.
package registry

import "time"

// Entry is one endpoint: how it's invoked, rendered, and documented.
//
// Field ordering mirrors the on-disk YAML so hand-edited entries read
// naturally top-to-bottom.
type Entry struct {
	// Category is the top-level cobra command segment (e.g., "serp", "labs").
	Category string `yaml:"category"`

	// Subcommand is the ordered path of positional segments below Category.
	// Example: for `dfseo serp google organic live`, Subcommand is
	// ["google", "organic", "live"].
	Subcommand []string `yaml:"subcommand"`

	// Path is the DataForSEO v3 sub-path (no leading slash). Example:
	// "serp/google/organic/live/regular". For task-mode entries this is the
	// `task_post` path (where the submission POST goes).
	Path string `yaml:"path"`

	// TaskGetPath is the v3 `task_get` path used to retrieve a previously
	// submitted async task's result (FR-026). Required for task-mode
	// entries; ignored for live-mode entries. Example:
	// "serp/google/organic/task_get/advanced". The synthesizer joins
	// "<TaskGetPath>/<id>" when polling and the value is also persisted
	// onto the Record so `dfseo task get` knows where to look later.
	TaskGetPath string `yaml:"task_get_path"`

	// Method is "GET" or "POST" (case-insensitive; normalized on validate).
	Method string `yaml:"method"`

	// Mode is "live" or "task". Task-mode entries submit to Path (a
	// task_post endpoint) and persist a Record for resume; with `--wait`
	// the synthesizer additionally polls TaskGetPath/<id> until ready and
	// runs the final response through the normal output pipeline (FR-025,
	// FR-027).
	Mode string `yaml:"mode"`

	// Description is the one-liner shown in the --help header.
	Description string `yaml:"description"`

	// HelpText is the long-form doc body (plain text / light markdown).
	HelpText string `yaml:"help_text"`

	// CreditCost is a human-readable cost hint (e.g. "$0.002 per call").
	CreditCost string `yaml:"credit_cost"`

	// Example is a copy-pasteable invocation shown in --help.
	Example string `yaml:"example"`

	// Flags declare the CLI flags synthesized for this command.
	Flags []Flag `yaml:"flags"`

	// PathParams declare OpenAPI path-parameter substitutions for this entry
	// (e.g. the `{country}` segment in `serp/google/locations/{country}`).
	// Each declared name must appear as a `{name}` placeholder in Path.
	// At request time the synthesizer substitutes the matching flag value
	// into the path; when an optional param is unset it strips the trailing
	// segment so the bare endpoint is hit instead.
	PathParams []PathParam `yaml:"path_params"`

	// Defaults are merged into the outbound request (body for POST, query for
	// GET) before per-flag values are layered on top.
	Defaults map[string]any `yaml:"defaults"`

	// DefaultFields feeds pipeline.Options.DefaultFields (FR-016).
	DefaultFields []string `yaml:"default_fields"`

	// ResponseSample is inline JSON/TOON printed verbatim in --help. Prefer
	// this for short responses; use ResponseSampleRef for longer ones.
	ResponseSample string `yaml:"response_sample"`

	// ResponseSampleRef is a path relative to the embedded FS pointing at a
	// sample file. Loader resolves it and inlines the contents.
	ResponseSampleRef string `yaml:"response_sample_ref"`

	// TTLOverride lets a specific endpoint diverge from the global cache TTL.
	// Zero = use cli.Active.CacheTTL / cfg.Cache.DefaultTTL.
	TTLOverride time.Duration `yaml:"ttl_override"`
}

// Flag describes one CLI flag for a synthesized subcommand.
type Flag struct {
	// Name is the long flag name without leading dashes (e.g. "keyword").
	Name string `yaml:"name"`

	// Short is an optional single-letter shorthand (e.g. "k").
	Short string `yaml:"short"`

	// Type is one of "string", "int", "bool", "stringSlice", "duration".
	Type string `yaml:"type"`

	// Required marks the flag required via cobra.MarkFlagRequired.
	Required bool `yaml:"required"`

	// Default is the flag's zero-input value. Type must match Type.
	Default any `yaml:"default"`

	// Help is the usage string shown by cobra.
	Help string `yaml:"help"`

	// BodyKey overrides where the flag value lands in the POST body. Dotted
	// keys are NOT supported in MVP — the value is placed at the top level.
	// Empty string with an empty QueryKey means: POST → body[Name],
	// GET → query[Name].
	BodyKey string `yaml:"body_key"`

	// QueryKey overrides the GET query parameter name.
	QueryKey string `yaml:"query_key"`

	// Batch marks this flag as the batch-input slot for the endpoint
	// (FR-028..FR-031). The flag must be of type "stringSlice"; when set,
	// the synthesizer also exposes --file, --concurrency, and --dry-run on
	// the leaf command and routes execution through the batch executor.
	// At most one flag per entry may set Batch=true.
	Batch bool `yaml:"batch"`

	// BatchSize is the maximum number of items per chunk. 0 falls back to
	// the package default (100) which matches DataForSEO's hard cap on most
	// list-of-targets endpoints. Only meaningful when Batch is true.
	BatchSize int `yaml:"batch_size"`
}

// PathParam describes one OpenAPI path-parameter substitution. The flag the
// synthesizer binds for the user is named after Name (already kebab-cased by
// the generator); the wire-side placeholder in Entry.Path is the same name.
//
// Required mirrors the OpenAPI spec's `required:` field. The generator merges
// "bare + parameterised" sibling endpoints into one entry and forces every
// resulting PathParam to Required: false — the bare variant proves the param
// is functionally optional. Hand-curated entries can mark Required: true to
// keep the substitution mandatory.
type PathParam struct {
	// Name is the placeholder name as it appears in Entry.Path (e.g.
	// "country" for "serp/google/locations/{country}"). The generator
	// produces names already in kebab-case so the bound cobra flag name and
	// the placeholder name are byte-identical.
	Name string `yaml:"name"`

	// Required marks the path-param as mandatory. When false and the flag
	// is unset, the synthesizer strips the matching trailing segment.
	Required bool `yaml:"required"`

	// Help is the cobra usage string for the bound flag.
	Help string `yaml:"help"`
}

// Registry is an in-memory collection of entries. Order within Entries is the
// YAML load order and is preserved; the synthesizer does not assume sortedness.
type Registry struct {
	Entries []Entry
}

// Mode constants.
const (
	ModeLive = "live"
	ModeTask = "task"
)
