// Package logs implements the rotated JSON-lines request log per FR-041,
// plus the reader used by `dfseo logs tail` / `dfseo logs stats` (FR-042).
//
// The on-disk layout is single-file with numeric rotation:
//
//	~/.config/dfseo/logs/requests.log     # current
//	~/.config/dfseo/logs/requests.log.1   # most recent rotated
//	~/.config/dfseo/logs/requests.log.2
//	... up to .5 (oldest dropped)
//
// One JSON object per line. Each line is self-describing — readers parse
// individually so a torn final write doesn't poison the rest of the file.
//
// Disable mechanism (FR-043 placeholder)
//
// Two ways to disable, both honored by the production Writer:
//  1. The DFSEO_LOG_OFF=1 env var (process-wide; survives a flag wiring lag).
//  2. context.Context carrying logs.WithDisabled — for invocation-scoped
//     `--log-off`. The flag plumbing is a sibling task; we only define the
//     mechanism here.
//
// Writes never block real work: any IO error is swallowed. The log is
// telemetry, not data.
package logs

import (
	"context"
	"encoding/json"
	"time"
)

// CacheState mirrors the FR-041 schema: cache hit/miss/bypass per request.
type CacheState string

// Cache state constants. "bypass" covers --no-cache, no-cache scenarios where
// neither lookup nor put runs, AND task-mode submissions (which deliberately
// skip caching).
const (
	CacheHit    CacheState = "hit"
	CacheMiss   CacheState = "miss"
	CacheBypass CacheState = "bypass"
)

// Entry is one JSON-lines record. Field tags match the FR-041 wire shape
// verbatim — agents and grep will key on these names.
type Entry struct {
	// TS is the request-completion timestamp in RFC 3339 with second
	// precision plus 'Z' for UTC. Stamping at completion (not start) keeps
	// retry attempts collapsed to one row per logical call.
	TS time.Time `json:"ts"`

	// Cmd is the cobra command path (e.g. "serp google organic live") so
	// agents can correlate log rows with the user-facing CLI surface, not
	// the lower-level v3 endpoint path.
	Cmd string `json:"cmd"`

	// Env is "live" or "sandbox".
	Env string `json:"env"`

	// Endpoint is the v3 sub-path actually hit (e.g.
	// "serp/google/organic/live/regular"). For task-mode this is the
	// task_post path on submit and task_get path on poll completions.
	Endpoint string `json:"endpoint"`

	// Cache is one of "hit", "miss", "bypass".
	Cache CacheState `json:"cache"`

	// Credits is the float "cost" pulled from the response envelope's
	// top-level "cost" field (DataForSEO convention). Zero on cache hits
	// (we don't re-bill) and on errors.
	Credits float64 `json:"credits"`

	// LatencyMS is the wall time the HTTP call took, in milliseconds.
	// Zero for cache hits.
	LatencyMS int64 `json:"latency_ms"`

	// StatusCode is the HTTP status when known. For cache hits we record
	// 200 — the entry was successful at some prior point. For network
	// failures we record 0.
	StatusCode int `json:"status_code"`

	// SizeBytes is the response body size. For cache hits this is the
	// served body's size.
	SizeBytes int64 `json:"size_bytes"`
}

// MarshalLine returns the JSON-lines encoding (no trailing newline).
func (e Entry) MarshalLine() ([]byte, error) {
	return json.Marshal(e)
}

// disabledKey is the unexported context key for invocation-scoped disable.
type disabledKey struct{}

// WithDisabled returns a context that, when passed to a Writer's Write call,
// suppresses logging for that invocation. Wiring `--log-off` to call this is
// a sibling task; the writer honors it today.
func WithDisabled(ctx context.Context) context.Context {
	return context.WithValue(ctx, disabledKey{}, true)
}

// IsDisabled reports whether ctx carries the WithDisabled marker.
func IsDisabled(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(disabledKey{}).(bool)
	return v
}
