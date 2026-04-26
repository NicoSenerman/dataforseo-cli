package logs

import (
	"bufio"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"sort"
	"time"
)

// Stats summarizes a window of log entries (used by `dfseo logs stats`).
//
// The window is "everything currently on disk" — we don't time-cap because
// a 5-file rotation already bounds the corpus. p50/p95 are computed across
// network-attempt entries (cache != hit) so cache hits don't skew latency
// numbers toward zero.
type Stats struct {
	// Total is every entry we successfully decoded across all log files.
	Total int `json:"total"`

	// ByCache tallies entries by cache state.
	ByCache map[CacheState]int `json:"by_cache"`

	// ByEnv tallies entries by env (live/sandbox/...).
	ByEnv map[string]int `json:"by_env"`

	// TotalCredits is the sum of Entry.Credits.
	TotalCredits float64 `json:"total_credits"`

	// LatencyP50 / LatencyP95 are computed only over entries that
	// actually hit the network (cache != hit). Zero if no such entries
	// exist.
	LatencyP50 int64 `json:"latency_p50_ms"`
	LatencyP95 int64 `json:"latency_p95_ms"`

	// Window describes the time range of included entries; zero values
	// mean "no entries".
	Earliest time.Time `json:"earliest"`
	Latest   time.Time `json:"latest"`
}

// NewStats returns a zero-valued Stats with maps initialized so callers
// can range over them safely.
func NewStats() Stats {
	return Stats{
		ByCache: map[CacheState]int{},
		ByEnv:   map[string]int{},
	}
}

// Tail returns the last n entries across all log files (active +
// rotated), oldest-first. The returned slice is bounded by n; if fewer
// than n entries exist, all are returned. Malformed lines are silently
// skipped — the log is best-effort telemetry.
func Tail(files []string, n int) ([]Entry, error) {
	if n <= 0 {
		return nil, nil
	}
	// Walk newest-first (active log → .1 → .2 → ...). Within each file
	// we read entries in arrival order and prepend; once we have n we
	// stop. files[0] is the active (most-recent) file per ListFiles.
	collected := make([]Entry, 0, n)

	// We need newest-first across files (so we can stop early), but
	// within a file the newest entries are at the bottom. We read each
	// file fully, take its tail, and merge.
	for _, path := range files {
		entries, err := readAll(path)
		if err != nil {
			return nil, err
		}
		// Take from the bottom of this file (newest first) until full.
		for i := len(entries) - 1; i >= 0; i-- {
			if len(collected) >= n {
				break
			}
			collected = append(collected, entries[i])
		}
		if len(collected) >= n {
			break
		}
	}
	// We collected newest-first; reverse to oldest-first for display.
	for i, j := 0, len(collected)-1; i < j; i, j = i+1, j-1 {
		collected[i], collected[j] = collected[j], collected[i]
	}
	return collected, nil
}

// Aggregate returns a Stats summary of every entry across files. Missing
// files are tolerated (a fresh install has no log file at all and that's
// fine — callers see Total=0).
func Aggregate(files []string) (Stats, error) {
	st := NewStats()
	var latencies []int64

	for _, path := range files {
		entries, err := readAll(path)
		if err != nil {
			return st, err
		}
		for _, e := range entries {
			st.Total++
			st.ByCache[e.Cache]++
			st.ByEnv[e.Env]++
			st.TotalCredits += e.Credits
			if e.Cache != CacheHit && e.LatencyMS > 0 {
				latencies = append(latencies, e.LatencyMS)
			}
			if st.Earliest.IsZero() || e.TS.Before(st.Earliest) {
				st.Earliest = e.TS
			}
			if e.TS.After(st.Latest) {
				st.Latest = e.TS
			}
		}
	}
	st.LatencyP50 = percentile(latencies, 50)
	st.LatencyP95 = percentile(latencies, 95)
	return st, nil
}

// readAll parses every JSON line in path. Missing files return an empty
// slice + nil error so a never-written log doesn't cascade into an error
// in `dfseo logs tail`.
func readAll(path string) ([]Entry, error) {
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	defer f.Close()

	var out []Entry
	sc := bufio.NewScanner(f)
	// Lines can hold a long body endpoint; bump the buffer beyond the
	// 64KB default. 1MB is a safe upper bound — Entry has no body field.
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		var e Entry
		if err := json.Unmarshal(sc.Bytes(), &e); err != nil {
			continue // tolerate torn / corrupt lines
		}
		out = append(out, e)
	}
	// A scanner error on a partial last line is non-fatal: telemetry,
	// not data. Drop and return what we have.
	return out, nil
}

// percentile returns the p-th percentile (0-100) using nearest-rank.
// Returns 0 for an empty slice. The slice is sorted in place.
func percentile(xs []int64, p int) int64 {
	if len(xs) == 0 {
		return 0
	}
	// Don't mutate the caller's slice ordering when reused.
	sorted := make([]int64, len(xs))
	copy(sorted, xs)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })

	// nearest-rank: ceil(p/100 * N), clamped to [1, N]
	rank := (p*len(sorted) + 99) / 100
	if rank < 1 {
		rank = 1
	}
	if rank > len(sorted) {
		rank = len(sorted)
	}
	return sorted[rank-1]
}
