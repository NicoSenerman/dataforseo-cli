package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"text/tabwriter"

	"github.com/KLIXPERT-io/dataforseo-cli/internal/cache"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/errs"
	"github.com/spf13/cobra"
)

// cacheCmd is the parent of cache clean/stats/path. It prints help only —
// there is no default action to avoid surprising an agent.
var cacheCmd = &cobra.Command{
	Use:   "cache",
	Short: "Inspect and manage the local response cache",
	Long: `Manage the on-disk response cache used by dfseo to skip network calls on
repeat queries (FR-018..FR-023). The cache lives under ~/.config/dfseo/cache/
and is bounded by a 10k-entry / 500MB LRU cap.

Subcommands:
  clean  Delete expired entries + enforce LRU caps.
  stats  Show entry count, bytes, and hit/miss counters.
  path   Print the resolved cache root (for manual ls/rm).`,
	RunE: func(cmd *cobra.Command, _ []string) error {
		return cmd.Help()
	},
}

var cacheCleanCmd = &cobra.Command{
	Use:   "clean",
	Short: "Remove expired entries and enforce LRU caps",
	RunE:  runCacheClean,
}

var (
	cacheStatsReset bool
	cacheStatsJSON  bool
)

var cacheStatsCmd = &cobra.Command{
	Use:   "stats",
	Short: "Print cache size + hit/miss counters",
	RunE:  runCacheStats,
}

var cachePathCmd = &cobra.Command{
	Use:   "path",
	Short: "Print the resolved cache root directory",
	RunE:  runCachePath,
}

// cacheGetCmd implements FR-024: dump a raw cached body regardless of TTL.
// We accept either the full sha256 hex hash or a >=6 char unique prefix so a
// human debugging from `cache stats` (or `ls` of the cache dir) can grab a
// short id without juggling 64 hex chars.
var cacheGetCmd = &cobra.Command{
	Use:   "get <hash-or-prefix>",
	Short: "Dump the raw cached response by hash/prefix (FR-024, ignores TTL)",
	Long: `Resolves the given identifier against the cache directory and prints
the cached response body to stdout. Useful for offline debugging and golden-
file extraction; bypasses TTL because expired bodies are still on disk until
the next GC sweep.

Resolution rules:
  - 64 hex chars → exact hash (single lookup, fast).
  - 6..63 hex chars → unique-prefix match across both env namespaces. An
    ambiguous prefix errors with the candidate list so you can disambiguate.
  - shorter → rejected (too likely to collide).

Cache misses produce an FS error (exit 7), not silent empty output.`,
	Args: cobra.ExactArgs(1),
	RunE: runCacheGet,
}

func init() {
	cacheStatsCmd.Flags().BoolVar(&cacheStatsReset, "reset", false, "zero counters before printing")
	cacheStatsCmd.Flags().BoolVar(&cacheStatsJSON, "json", false, "emit stats as JSON")

	cacheCmd.AddCommand(cacheCleanCmd)
	cacheCmd.AddCommand(cacheStatsCmd)
	cacheCmd.AddCommand(cachePathCmd)
	cacheCmd.AddCommand(cacheGetCmd)
	rootCmd.AddCommand(cacheCmd)
}

// minCachePrefixLen is the smallest accepted prefix for FR-024 lookup. 6
// hex chars = 24 bits ≈ 16M space, more than enough for hand-typed dumps
// while reducing accidental collision risk on sparse cache dirs.
const minCachePrefixLen = 6

// runCacheGet performs the FR-024 dump. We resolve the hash, read the .json
// body file, and write it raw to stdout. No envelope-strip / pipeline / TTL —
// the user wants the bytes as-stored.
func runCacheGet(cmd *cobra.Command, args []string) error {
	id := strings.TrimSpace(args[0])
	if id == "" {
		return errs.NewUsage("cache get: hash or prefix is required")
	}
	if !isHexLower(id) {
		return errs.NewUsage(fmt.Sprintf(
			"cache get: %q is not a hex hash (expected lowercase 0-9a-f)", id))
	}
	if len(id) < minCachePrefixLen && len(id) != 64 {
		return errs.NewUsage(fmt.Sprintf(
			"cache get: prefix %q too short (need %d+ chars, or the full 64-char hash)",
			id, minCachePrefixLen))
	}

	store, err := openStore()
	if err != nil {
		return err
	}

	bodyPath, err := resolveCacheBody(store.Root(), id)
	if err != nil {
		return err
	}

	body, err := os.ReadFile(bodyPath)
	if err != nil {
		return errs.NewFS(fmt.Sprintf("cache get: read %q: %v", bodyPath, err))
	}

	w := cmd.OutOrStdout()
	if _, werr := w.Write(body); werr != nil {
		return errs.NewFS(fmt.Sprintf("cache get: write stdout: %v", werr))
	}
	if !strings.HasSuffix(string(body), "\n") {
		_, _ = w.Write([]byte("\n"))
	}
	return nil
}

// resolveCacheBody walks the cache root looking for the body file matching
// id. Returns the absolute body path, an FS error on miss, or a usage error
// when the prefix is ambiguous.
//
// The cache layout is <root>/<env>/<category>/<prefix2>/<key>.json — the
// expensive walk is a single env+category+prefix2 dir at most, except for
// short user-supplied prefixes that may straddle prefix shards.
func resolveCacheBody(root, id string) (string, error) {
	full := len(id) == 64
	// Short-circuit when we have the full hash: just check both envs in the
	// expected prefix-2 shard. This is the hot path for tooling that already
	// holds the hash from a prior `cache stats --json` call.
	if full {
		shard := id[:2]
		var hits []string
		for _, env := range []string{"live", "sandbox"} {
			envRoot := filepath.Join(root, env)
			cats, err := os.ReadDir(envRoot)
			if err != nil {
				if errors.Is(err, fs.ErrNotExist) {
					continue
				}
				return "", errs.NewFS(fmt.Sprintf("cache get: scan %q: %v", envRoot, err))
			}
			for _, c := range cats {
				if !c.IsDir() {
					continue
				}
				candidate := filepath.Join(envRoot, c.Name(), shard, id+".json")
				if st, err := os.Stat(candidate); err == nil && !st.IsDir() {
					hits = append(hits, candidate)
				}
			}
		}
		if len(hits) == 0 {
			return "", errs.NewFS(fmt.Sprintf("cache get: no entry for hash %q", id))
		}
		// If both envs cached the same hash (shouldn't happen — env is in the
		// key — but be defensive), prefer live so the result is deterministic.
		sort.Strings(hits)
		return hits[0], nil
	}

	// Prefix path: walk every env/category/prefix2 directory whose prefix2
	// matches the user's first two chars; below that, list and string-match.
	var matches []string
	shard := id[:2]
	for _, env := range []string{"live", "sandbox"} {
		envRoot := filepath.Join(root, env)
		cats, err := os.ReadDir(envRoot)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return "", errs.NewFS(fmt.Sprintf("cache get: scan %q: %v", envRoot, err))
		}
		for _, c := range cats {
			if !c.IsDir() {
				continue
			}
			shardDir := filepath.Join(envRoot, c.Name(), shard)
			files, err := os.ReadDir(shardDir)
			if err != nil {
				if errors.Is(err, fs.ErrNotExist) {
					continue
				}
				return "", errs.NewFS(fmt.Sprintf("cache get: scan %q: %v", shardDir, err))
			}
			for _, f := range files {
				name := f.Name()
				if f.IsDir() || !strings.HasSuffix(name, ".json") || strings.HasSuffix(name, ".meta.json") {
					continue
				}
				key := strings.TrimSuffix(name, ".json")
				if strings.HasPrefix(key, id) {
					matches = append(matches, filepath.Join(shardDir, name))
				}
			}
		}
	}
	if len(matches) == 0 {
		return "", errs.NewFS(fmt.Sprintf("cache get: no entry matches prefix %q", id))
	}
	if len(matches) > 1 {
		// Surface candidates so the human can re-run with a longer prefix.
		sort.Strings(matches)
		hashes := make([]string, 0, len(matches))
		for _, m := range matches {
			hashes = append(hashes, strings.TrimSuffix(filepath.Base(m), ".json"))
		}
		return "", errs.NewUsage(fmt.Sprintf(
			"cache get: prefix %q is ambiguous (%d matches): %s",
			id, len(hashes), strings.Join(hashes, ", ")))
	}
	return matches[0], nil
}

// isHexLower reports whether s is non-empty lowercase hexadecimal. Cache
// keys are sha256 hex (lowercase), so anything else can short-circuit
// before we hit the filesystem.
func isHexLower(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		switch {
		case r >= '0' && r <= '9':
		case r >= 'a' && r <= 'f':
		default:
			return false
		}
	}
	return true
}

// openStore constructs a Store rooted at the resolved config dir. Kept local
// to this file so the rest of cmd/dfseo doesn't accumulate a cache dep before
// registry-call needs it.
func openStore() (*cache.Store, error) {
	return cache.New(cache.Options{})
}

func runCacheClean(cmd *cobra.Command, _ []string) error {
	s, err := openStore()
	if err != nil {
		return err
	}
	rep, err := s.Clean()
	if err != nil {
		return err
	}
	w := cmd.OutOrStdout()
	fmt.Fprintf(w, "cache clean: expired=%d evicted_count=%d evicted_bytes=%d reclaimed=%d elapsed=%s\n",
		rep.ExpiredDeleted, rep.EvictedForCount, rep.EvictedForBytes, rep.BytesReclaimed, rep.Elapsed)
	return nil
}

func runCacheStats(cmd *cobra.Command, _ []string) error {
	s, err := openStore()
	if err != nil {
		return err
	}
	if cacheStatsReset {
		if err := s.ResetCounters(); err != nil {
			return err
		}
	}
	st, err := s.Stats()
	if err != nil {
		return err
	}
	w := cmd.OutOrStdout()
	if cacheStatsJSON {
		out, err := json.MarshalIndent(st, "", "  ")
		if err != nil {
			return err
		}
		fmt.Fprintln(w, string(out))
		return nil
	}
	return writeStatsTable(w, st)
}

// writeStatsTable renders Stats as a small tab-aligned table.
func writeStatsTable(w io.Writer, st cache.Stats) error {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintf(tw, "root\t%s\n", st.Root)
	fmt.Fprintf(tw, "entries\t%d\n", st.Entries)
	fmt.Fprintf(tw, "bytes\t%d\n", st.Bytes)
	fmt.Fprintf(tw, "hits\t%d\n", st.Hits)
	fmt.Fprintf(tw, "misses\t%d\n", st.Misses)
	if !st.ResetAt.IsZero() {
		fmt.Fprintf(tw, "reset_at\t%s\n", st.ResetAt.Format("2006-01-02T15:04:05Z07:00"))
	}
	for _, env := range []cache.Env{cache.EnvLive, cache.EnvSandbox} {
		es := st.PerEnv[env]
		fmt.Fprintf(tw, "%s.entries\t%d\n", env, es.Entries)
		fmt.Fprintf(tw, "%s.bytes\t%d\n", env, es.Bytes)
	}
	return tw.Flush()
}

func runCachePath(cmd *cobra.Command, _ []string) error {
	s, err := openStore()
	if err != nil {
		return err
	}
	fmt.Fprintln(cmd.OutOrStdout(), s.Root())
	return nil
}
