// Package cli holds shared CLI state populated by the root command.
package cli

import (
	"fmt"
	"io"
	"os"
	"time"

	"golang.org/x/term"
)

// EnvLogOff mirrors the --log-off flag for sibling packages (e.g. the request
// log writer) that don't import internal/cli. PreRunE sets this to "1" when the
// flag is present so the writer can short-circuit without a flag plumbed
// through every call site (FR-043).
const EnvLogOff = "DFSEO_LOG_OFF"

// Globals captures values parsed from the root's persistent flags. Later packages
// (http, cache, pipeline) read from this struct instead of re-parsing flags.
type Globals struct {
	Format   string        // toon|json|table (FR-010, FR-011)
	Filter   string        // JSONPath filter (FR-013)
	Raw      bool          // emit full envelope (FR-012)
	Sandbox  bool          // route to sandbox base URL (FR-047)
	Live     bool          // force live base URL (FR-048)
	NoCache  bool          // bypass cache read+write (FR-020)
	CacheTTL time.Duration // per-invocation TTL override (FR-019)
	Verbose  bool          // stderr HTTP request/response dump (FR-040)
	Limit    int           // list-result truncation (FR-014)
	Summary  bool          // aggregate-only output (FR-015)
	LogOff   bool          // disable request log for this invocation (FR-043, COULD)
	Stats    bool          // force telemetry line on stderr even when not a TTY (FR-017)
}

// Active is the process-wide Globals instance. PersistentPreRunE in root populates it.
// TODO(mvp-http): readers should treat this as read-only post-PreRun.
var Active = &Globals{}

// LastTelemetry holds the most recent FR-017 payload recorded by a leaf RunE.
// Process-wide because main.go reads it AFTER Execute returns; leaves write
// to it once they finish piping output. nil = no telemetry recorded for this
// invocation (e.g. `dfseo --help` or an error path).
var LastTelemetry *Telemetry

// RecordTelemetry stores t for the post-Execute emitter to pick up. Kept as a
// helper (not raw assignment) so callers don't have to import a pointer
// constructor; this makes the call sites read more naturally.
func RecordTelemetry(t Telemetry) {
	cp := t
	LastTelemetry = &cp
}

// Telemetry is the FR-017 stderr line payload. The synthesizer fills this in
// during the request lifecycle (cache hit/miss, age, output bytes) and Emit
// renders it on stderr at the end of a successful invocation when allowed.
//
// Fields use plain types so the renderer stays branch-light: a zero-value
// Telemetry renders as "[dfseo] cache=miss age=0s tokens~=0 credits=0".
type Telemetry struct {
	CacheStatus string        // "hit" | "miss" | "off"
	Age         time.Duration // age of the cached entry on a hit; 0 on miss/off
	OutputBytes int           // bytes written to stdout (used to derive tokens)
	Credits     int           // credits charged (0 for cache hit)
}

// ShouldEmit reports whether the FR-017 telemetry line should be printed.
// True when --stats is set or stderr is a TTY. Stays a method so tests can
// supply a fake stderr without touching os.Stderr global state.
func (t Telemetry) ShouldEmit(stderr io.Writer, statsFlag bool) bool {
	if statsFlag {
		return true
	}
	if f, ok := stderr.(*os.File); ok {
		return term.IsTerminal(int(f.Fd()))
	}
	return false
}

// Emit writes the FR-017 stderr telemetry line. Format:
//
//	[dfseo] cache=hit age=2h12m tokens~=180 credits=0
//
// tokens is an approximation: len(stdout)/4 (~4 bytes per English token).
// We deliberately keep the rounding crude — the value is for cost feedback,
// not billing. Returns the number of bytes written for tests.
func (t Telemetry) Emit(stderr io.Writer) (int, error) {
	status := t.CacheStatus
	if status == "" {
		status = "miss"
	}
	tokens := t.OutputBytes / 4
	return fmt.Fprintf(stderr, "[dfseo] cache=%s age=%s tokens~=%d credits=%d\n",
		status, formatTelemetryAge(t.Age), tokens, t.Credits)
}

// formatTelemetryAge renders a Duration in the compact human form that
// matches the FR-017 sample (e.g. "2h12m", "45s"). Below 1s we round up to
// "0s" to avoid micro-second noise; otherwise we strip sub-second precision
// because telemetry doesn't need it.
func formatTelemetryAge(d time.Duration) string {
	if d <= 0 {
		return "0s"
	}
	if d < time.Second {
		return "0s"
	}
	// Round to seconds first; time.Duration.String drops trailing 0 components
	// so "2h12m0s" becomes "2h12m" automatically.
	return d.Round(time.Second).String()
}
