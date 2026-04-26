// Package cache implements the filesystem cache for dfseo per FR-018..FR-023.
//
// On-disk layout (rooted at <root>/cache/):
//
//	<env>/<category>/<key-prefix>/<full-key>.json       # Body
//	<env>/<category>/<key-prefix>/<full-key>.meta.json  # metadata (no Body)
//	counters.json                                       # hit/miss counters
//
// key-prefix is the first 2 hex chars of the sha256 cache key, to avoid
// flat directories with 10k+ entries. Both files are written atomically via
// tempfile + rename; callers observe either a complete entry or nothing.
//
// Concurrency
//
// dfseo is a single-user CLI but multiple concurrent invocations are plausible
// (scripts, parallel agents). We accept best-effort consistency: no lock files.
// Racing Put calls on the same key may result in one overwriting the other
// (both are valid responses); racing counter bumps may miscount by one.
//
// Bypass semantics
//
// --no-cache (FR-020) at the caller means the caller skips BOTH Lookup and
// Put. This package does not inspect that flag. Similarly --cache-ttl 0
// means the caller either skips Put entirely or passes ttl=0 (defensive
// no-op; see Put).
//
// The GC on CLI startup (FR-022) is exposed via Store.GC(); the caller
// (registry-call / root PersistentPreRunE) invokes it. Nothing here runs
// on init.
package cache

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/KLIXPERT-io/dataforseo-cli/internal/config"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/errs"
)

// Key is the opaque cache key (SHA-256 hex).
type Key string

// Env namespaces cache entries so live/sandbox never cross (FR-021).
type Env string

const (
	EnvLive    Env = "live"
	EnvSandbox Env = "sandbox"
)

// Valid reports whether e is a recognized environment.
func (e Env) Valid() bool {
	return e == EnvLive || e == EnvSandbox
}

// Entry is what we persist per key.
type Entry struct {
	Body          []byte    `json:"body,omitempty"`
	CachedAt      time.Time `json:"cached_at"`
	TTLExpiresAt  time.Time `json:"ttl_expires_at"`
	Env           Env       `json:"env"`
	Endpoint      string    `json:"endpoint"`
	Category      string    `json:"category"`
	Method        string    `json:"method"`
	BodyHashInput string    `json:"body_hash_input,omitempty"`
}

// meta is the on-disk mirror of Entry without Body. Body lives in the sibling
// <key>.json file; BodySize is the observed file size at write time (bytes).
type meta struct {
	CachedAt      time.Time `json:"cached_at"`
	TTLExpiresAt  time.Time `json:"ttl_expires_at"`
	Env           Env       `json:"env"`
	Endpoint      string    `json:"endpoint"`
	Category      string    `json:"category"`
	Method        string    `json:"method"`
	BodyHashInput string    `json:"body_hash_input,omitempty"`
	BodySize      int64     `json:"body_size"`
}

// Options configure a Store. Zero values are filled in with defaults from
// applyDefaults — callers can pass cache.Options{} safely.
type Options struct {
	Root         string        // base dir; if empty, derived from config.Dir()
	DefaultTTL   time.Duration // 24h default (FR-019)
	MaxEntries   int           // 10000 default (NFR scalability)
	MaxBytes     int64         // 500MB default
	EvictTo      int           // 8000 default — count target after LRU eviction
	EvictToBytes int64         // 400MB default — byte target after LRU eviction
	GCBudget     time.Duration // 100ms default (FR-022)
	Clock        func() time.Time
}

const (
	defaultTTL          = 24 * time.Hour
	defaultMaxEntries   = 10_000
	defaultMaxBytes     = 500 * 1024 * 1024
	defaultEvictTo      = 8_000
	defaultEvictToBytes = 400 * 1024 * 1024
	defaultGCBudget     = 100 * time.Millisecond
	dirPerm             = 0o700
	filePerm            = 0o600
)

func applyDefaults(o *Options) {
	if o.DefaultTTL == 0 {
		o.DefaultTTL = defaultTTL
	}
	if o.MaxEntries == 0 {
		o.MaxEntries = defaultMaxEntries
	}
	if o.MaxBytes == 0 {
		o.MaxBytes = defaultMaxBytes
	}
	if o.EvictTo == 0 {
		o.EvictTo = defaultEvictTo
	}
	if o.EvictToBytes == 0 {
		o.EvictToBytes = defaultEvictToBytes
	}
	if o.GCBudget == 0 {
		o.GCBudget = defaultGCBudget
	}
	if o.Clock == nil {
		o.Clock = time.Now
	}
}

// Store is a filesystem-backed cache.
type Store struct {
	root string
	opts Options

	// Counters are incremented atomically; persisted on Flush / Stats calls.
	// They are best-effort — racing invocations may miscount by ±1.
	hits   atomic.Uint64
	misses atomic.Uint64

	// Mutex guards counters.json read/modify/write to reduce torn writes
	// within a single process. Cross-process races are still possible but
	// acceptable (see package doc).
	countersMu sync.Mutex
}

// Stats summarizes cache state.
type Stats struct {
	Entries int              `json:"entries"`
	Bytes   int64            `json:"bytes"`
	Hits    uint64           `json:"hits"`
	Misses  uint64           `json:"misses"`
	PerEnv  map[Env]EnvStats `json:"per_env"`
	Root    string           `json:"root"`
	ResetAt time.Time        `json:"reset_at"`
}

// EnvStats is the per-env slice of Stats.
type EnvStats struct {
	Entries int   `json:"entries"`
	Bytes   int64 `json:"bytes"`
}

// CleanReport reports what a Clean or GC pass did.
type CleanReport struct {
	ExpiredDeleted  int           `json:"expired_deleted"`
	EvictedForCount int           `json:"evicted_for_count"`
	EvictedForBytes int           `json:"evicted_for_bytes"`
	BytesReclaimed  int64         `json:"bytes_reclaimed"`
	Elapsed         time.Duration `json:"elapsed"`
}

// countersFile is the persisted shape of counters.json.
type countersFile struct {
	Hits    uint64    `json:"hits"`
	Misses  uint64    `json:"misses"`
	ResetAt time.Time `json:"reset_at"`
}

// New creates a Store at the configured root, ensuring the layout exists.
func New(opts Options) (*Store, error) {
	applyDefaults(&opts)

	if opts.Root == "" {
		dir, err := config.Dir()
		if err != nil {
			return nil, err
		}
		opts.Root = dir
	}

	root := filepath.Join(opts.Root, "cache")
	if err := os.MkdirAll(root, dirPerm); err != nil {
		return nil, errs.NewFS(fmt.Sprintf("create cache root %q: %v", root, err))
	}

	s := &Store{root: root, opts: opts}

	// Seed counters from disk if present; silently reset on corruption (the
	// counters are telemetry, not data, so we never error the CLI on them).
	if c, err := s.loadCounters(); err == nil {
		s.hits.Store(c.Hits)
		s.misses.Store(c.Misses)
	}
	return s, nil
}

// Root returns the resolved <dir>/cache/ path.
func (s *Store) Root() string { return s.root }

// DeriveKey computes the cache key per FR-018:
//
//	sha256(env + "\n" + method + "\n" + path + "\n" + canonical-json(body))
//
// canonical-json sorts object keys recursively. A nil body serializes to the
// empty string so GET-style requests produce a stable key.
func DeriveKey(env Env, method, path string, body any) (Key, error) {
	canon, err := canonicalJSON(body)
	if err != nil {
		return "", errs.NewUsage(fmt.Sprintf("cache: canonical-json body: %v", err))
	}
	h := sha256.New()
	h.Write([]byte(string(env)))
	h.Write([]byte{'\n'})
	h.Write([]byte(strings.ToUpper(method)))
	h.Write([]byte{'\n'})
	h.Write([]byte(path))
	h.Write([]byte{'\n'})
	h.Write(canon)
	return Key(hex.EncodeToString(h.Sum(nil))), nil
}

// Lookup returns the cached Entry if present and not expired. Expired entries
// are treated as a miss (but left on disk; GC reclaims them later). A zero
// Entry with ok=false indicates a miss. err is reserved for IO failures.
func (s *Store) Lookup(key Key, env Env) (Entry, bool, error) {
	if !env.Valid() {
		return Entry{}, false, errs.NewUsage(fmt.Sprintf("cache: invalid env %q", env))
	}

	metaPath, bodyPath := s.paths(key, env, "")
	// We don't know category yet; scan for the meta file in <env>/**/<prefix>/<key>.meta.json.
	// In practice category is stable per endpoint so we also accept a caller-provided hint,
	// but Lookup must work without it. Walk the env subtree shallowly.
	resolved, err := s.resolveFromKey(key, env)
	if err != nil {
		s.misses.Add(1)
		return Entry{}, false, nil //nolint: nilerr // resolveFromKey returns IO errs; treat as miss
	}
	if resolved == "" {
		s.misses.Add(1)
		return Entry{}, false, nil
	}
	metaPath = resolved
	bodyPath = strings.TrimSuffix(metaPath, ".meta.json") + ".json"

	m, err := s.readMeta(metaPath)
	if err != nil {
		s.misses.Add(1)
		return Entry{}, false, nil
	}
	if m.Env != env {
		// Namespace isolation (FR-021): if somehow we landed on the wrong env
		// (shouldn't happen because env is a path component AND part of the key),
		// treat as a miss.
		s.misses.Add(1)
		return Entry{}, false, nil
	}
	now := s.opts.Clock()
	if !m.TTLExpiresAt.IsZero() && !now.Before(m.TTLExpiresAt) {
		s.misses.Add(1)
		return Entry{}, false, nil
	}

	body, err := os.ReadFile(bodyPath)
	if err != nil {
		s.misses.Add(1)
		return Entry{}, false, nil
	}

	// Touch mtime so LRU sees this as recently-used. Best-effort; ignore errors.
	_ = os.Chtimes(metaPath, now, now)

	s.hits.Add(1)
	return Entry{
		Body:          body,
		CachedAt:      m.CachedAt,
		TTLExpiresAt:  m.TTLExpiresAt,
		Env:           m.Env,
		Endpoint:      m.Endpoint,
		Category:      m.Category,
		Method:        m.Method,
		BodyHashInput: m.BodyHashInput,
	}, true, nil
}

// Put writes an Entry. ttl < 0 means "use DefaultTTL"; ttl == 0 is a no-op
// (caller should just skip this call, but we honor ttl=0 defensively).
func (s *Store) Put(key Key, env Env, category, method, endpoint string, body []byte, ttl time.Duration, requestBody any) error {
	if ttl == 0 {
		return nil
	}
	if ttl < 0 {
		ttl = s.opts.DefaultTTL
	}
	if !env.Valid() {
		return errs.NewUsage(fmt.Sprintf("cache: invalid env %q", env))
	}
	if category == "" {
		category = "_unknown"
	}

	metaPath, bodyPath := s.paths(key, env, category)
	if err := os.MkdirAll(filepath.Dir(metaPath), dirPerm); err != nil {
		return errs.NewFS(fmt.Sprintf("cache: mkdir %q: %v", filepath.Dir(metaPath), err))
	}

	now := s.opts.Clock()

	// canonical repr of request body for debug (best-effort; on err we drop it).
	var hashInput string
	if requestBody != nil {
		if canon, err := canonicalJSON(requestBody); err == nil {
			hashInput = string(canon)
		}
	}

	m := meta{
		CachedAt:      now,
		TTLExpiresAt:  now.Add(ttl),
		Env:           env,
		Endpoint:      endpoint,
		Category:      category,
		Method:        strings.ToUpper(method),
		BodyHashInput: hashInput,
		BodySize:      int64(len(body)),
	}
	metaBytes, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return errs.NewFS(fmt.Sprintf("cache: marshal meta: %v", err))
	}

	// Write body first, then meta — readers look up the meta file to decide
	// whether a cache entry is valid, so the body must exist by the time
	// meta lands. Both use atomic rename.
	if err := writeAtomic(bodyPath, body); err != nil {
		return errs.NewFS(fmt.Sprintf("cache: write body %q: %v", bodyPath, err))
	}
	if err := writeAtomic(metaPath, metaBytes); err != nil {
		// Roll back body so we never leave a half-written entry.
		_ = os.Remove(bodyPath)
		return errs.NewFS(fmt.Sprintf("cache: write meta %q: %v", metaPath, err))
	}

	// Refresh mtime so LRU sees this as recently-used even if Put overwrote an
	// old entry (writeAtomic's rename updates ctime but some filesystems don't
	// refresh mtime as reliably).
	_ = os.Chtimes(metaPath, now, now)
	return nil
}

// Delete removes a single entry (body + meta). No-op if missing.
func (s *Store) Delete(key Key, env Env) error {
	resolved, err := s.resolveFromKey(key, env)
	if err != nil {
		return errs.NewFS(fmt.Sprintf("cache: resolve %q: %v", key, err))
	}
	if resolved == "" {
		return nil
	}
	bodyPath := strings.TrimSuffix(resolved, ".meta.json") + ".json"
	// Remove in any order; ignore ENOENT.
	if err := os.Remove(resolved); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return errs.NewFS(fmt.Sprintf("cache: remove meta %q: %v", resolved, err))
	}
	if err := os.Remove(bodyPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return errs.NewFS(fmt.Sprintf("cache: remove body %q: %v", bodyPath, err))
	}
	return nil
}

// Clean does a full sweep: removes expired entries, then enforces LRU caps.
func (s *Store) Clean() (CleanReport, error) {
	return s.sweep(0)
}

// GC is the opportunistic, time-budgeted variant (FR-022).
func (s *Store) GC() (CleanReport, error) {
	return s.sweep(s.opts.GCBudget)
}

// Stats returns aggregate + per-env counts and the persisted counters.
func (s *Store) Stats() (Stats, error) {
	st := Stats{
		Hits:   s.hits.Load(),
		Misses: s.misses.Load(),
		PerEnv: map[Env]EnvStats{},
		Root:   s.root,
	}
	if c, err := s.loadCounters(); err == nil {
		st.ResetAt = c.ResetAt
	}

	for _, env := range []Env{EnvLive, EnvSandbox} {
		envRoot := filepath.Join(s.root, string(env))
		es, err := walkSize(envRoot)
		if err != nil {
			return Stats{}, err
		}
		st.PerEnv[env] = es
		st.Entries += es.Entries
		st.Bytes += es.Bytes
	}

	// Persist the latest counters so they survive across invocations.
	_ = s.saveCounters(st.ResetAt)
	return st, nil
}

// ResetCounters zeroes the hit/miss counters and stamps reset_at=now.
func (s *Store) ResetCounters() error {
	s.hits.Store(0)
	s.misses.Store(0)
	return s.saveCounters(s.opts.Clock())
}

// paths returns the meta+body paths for a (key, env, category) tuple.
// When category is empty, the caller must use resolveFromKey instead.
func (s *Store) paths(key Key, env Env, category string) (metaPath, bodyPath string) {
	k := string(key)
	prefix := "zz"
	if len(k) >= 2 {
		prefix = k[:2]
	}
	base := filepath.Join(s.root, string(env), category, prefix)
	metaPath = filepath.Join(base, k+".meta.json")
	bodyPath = filepath.Join(base, k+".json")
	return
}

// resolveFromKey finds the .meta.json file for key under the given env
// namespace (searching across all categories). Returns "" if not found.
// We don't track a key→category index; we accept the linear scan because
// prefix sharding bounds each directory to 1/256 of total entries.
func (s *Store) resolveFromKey(key Key, env Env) (string, error) {
	k := string(key)
	prefix := "zz"
	if len(k) >= 2 {
		prefix = k[:2]
	}
	envRoot := filepath.Join(s.root, string(env))
	entries, err := os.ReadDir(envRoot)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", nil
		}
		return "", err
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		candidate := filepath.Join(envRoot, e.Name(), prefix, k+".meta.json")
		if st, err := os.Stat(candidate); err == nil && !st.IsDir() {
			return candidate, nil
		}
	}
	return "", nil
}

// readMeta loads and decodes a meta file.
func (s *Store) readMeta(path string) (meta, error) {
	var m meta
	data, err := os.ReadFile(path)
	if err != nil {
		return m, err
	}
	if err := json.Unmarshal(data, &m); err != nil {
		return m, err
	}
	return m, nil
}

// sweep walks the tree and deletes expired entries; then enforces count/byte
// caps via LRU eviction. budget==0 means "no limit"; otherwise we abort the
// walk (but still report partial progress) once elapsed > budget.
func (s *Store) sweep(budget time.Duration) (CleanReport, error) {
	start := s.opts.Clock()
	rep := CleanReport{}

	type item struct {
		metaPath string
		bodyPath string
		mtime    time.Time
		size     int64
	}
	var live []item

	deadline := time.Time{}
	if budget > 0 {
		deadline = start.Add(budget)
	}

	walkErr := filepath.WalkDir(s.root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			// Tolerate transient errors (e.g. a racing Delete); keep walking.
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".meta.json") {
			return nil
		}
		if !deadline.IsZero() && s.opts.Clock().After(deadline) {
			return filepath.SkipAll
		}
		m, err := s.readMeta(path)
		if err != nil {
			// Corrupt meta — best-effort remove it and its body sibling.
			bodyPath := strings.TrimSuffix(path, ".meta.json") + ".json"
			_ = os.Remove(path)
			_ = os.Remove(bodyPath)
			return nil
		}
		bodyPath := strings.TrimSuffix(path, ".meta.json") + ".json"
		info, statErr := os.Stat(path)
		size := m.BodySize
		if bodyInfo, err := os.Stat(bodyPath); err == nil {
			size = bodyInfo.Size()
		}

		// Expired?
		if !m.TTLExpiresAt.IsZero() && !s.opts.Clock().Before(m.TTLExpiresAt) {
			_ = os.Remove(path)
			_ = os.Remove(bodyPath)
			rep.ExpiredDeleted++
			rep.BytesReclaimed += size
			return nil
		}
		if statErr == nil {
			live = append(live, item{metaPath: path, bodyPath: bodyPath, mtime: info.ModTime(), size: size})
		}
		return nil
	})
	if walkErr != nil && !errors.Is(walkErr, filepath.SkipAll) {
		return rep, errs.NewFS(fmt.Sprintf("cache: sweep: %v", walkErr))
	}

	// LRU eviction: always evaluated, even under budget — it's cheap relative
	// to the walk we just did. Skip if no caps exceeded.
	entryCount := len(live)
	var totalBytes int64
	for _, it := range live {
		totalBytes += it.size
	}
	if entryCount > s.opts.MaxEntries || totalBytes > s.opts.MaxBytes {
		// Sort oldest-first.
		sort.Slice(live, func(i, j int) bool { return live[i].mtime.Before(live[j].mtime) })

		// Count-based eviction.
		target := entryCount
		if entryCount > s.opts.MaxEntries {
			target = s.opts.EvictTo
		}
		i := 0
		for entryCount > target {
			it := live[i]
			_ = os.Remove(it.metaPath)
			_ = os.Remove(it.bodyPath)
			rep.EvictedForCount++
			rep.BytesReclaimed += it.size
			totalBytes -= it.size
			entryCount--
			i++
		}

		// Byte-based eviction on whatever remains.
		byteTarget := totalBytes
		if totalBytes > s.opts.MaxBytes {
			byteTarget = s.opts.EvictToBytes
		}
		for totalBytes > byteTarget && i < len(live) {
			it := live[i]
			_ = os.Remove(it.metaPath)
			_ = os.Remove(it.bodyPath)
			rep.EvictedForBytes++
			rep.BytesReclaimed += it.size
			totalBytes -= it.size
			i++
		}
	}

	rep.Elapsed = s.opts.Clock().Sub(start)
	return rep, nil
}

// walkSize returns entry count + total bytes for a single env subtree.
func walkSize(envRoot string) (EnvStats, error) {
	var es EnvStats
	err := filepath.WalkDir(envRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		// Count only .meta.json as entries; body file contributes to bytes.
		if strings.HasSuffix(d.Name(), ".meta.json") {
			es.Entries++
		}
		if strings.HasSuffix(d.Name(), ".json") && !strings.HasSuffix(d.Name(), ".meta.json") {
			if info, err := d.Info(); err == nil {
				es.Bytes += info.Size()
			}
		}
		return nil
	})
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return es, errs.NewFS(fmt.Sprintf("cache: stat %q: %v", envRoot, err))
	}
	return es, nil
}

// writeAtomic writes data to path via a sibling tempfile + rename.
func writeAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer func() {
		// Best-effort cleanup if rename never happened.
		_ = os.Remove(tmpPath)
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(filePerm); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpPath, path)
}

// countersPath is <root>/counters.json (not nested under an env).
func (s *Store) countersPath() string { return filepath.Join(s.root, "counters.json") }

// loadCounters reads counters.json. A missing file returns a zero-valued
// record without error. A corrupt file is silently reset — counters are
// telemetry, never data.
func (s *Store) loadCounters() (countersFile, error) {
	s.countersMu.Lock()
	defer s.countersMu.Unlock()
	var c countersFile
	data, err := os.ReadFile(s.countersPath())
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return countersFile{ResetAt: s.opts.Clock()}, nil
		}
		return c, err
	}
	if err := json.Unmarshal(data, &c); err != nil {
		// Corrupt — reset cleanly rather than error out. See package doc.
		return countersFile{ResetAt: s.opts.Clock()}, nil
	}
	return c, nil
}

// saveCounters persists the current counter values. resetAt must be non-zero;
// if zero, we seed it to now (first-run behavior).
func (s *Store) saveCounters(resetAt time.Time) error {
	s.countersMu.Lock()
	defer s.countersMu.Unlock()
	if resetAt.IsZero() {
		resetAt = s.opts.Clock()
	}
	c := countersFile{
		Hits:    s.hits.Load(),
		Misses:  s.misses.Load(),
		ResetAt: resetAt,
	}
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return errs.NewFS(fmt.Sprintf("cache: marshal counters: %v", err))
	}
	if err := os.MkdirAll(s.root, dirPerm); err != nil {
		return errs.NewFS(fmt.Sprintf("cache: mkdir root: %v", err))
	}
	return writeAtomic(s.countersPath(), data)
}

// canonicalJSON produces a byte slice whose bytes are stable across key
// orderings. nil inputs map to the empty string so callers can pass a GET-
// style request body as `nil`.
//
// Strategy: marshal via encoding/json, then re-decode into `any` and re-encode
// with our own walker that sorts map keys. Using interface{} preserves all
// JSON primitives and avoids introducing a dependency.
func canonicalJSON(v any) ([]byte, error) {
	if v == nil {
		return []byte{}, nil
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	// If v is already a []byte of JSON, prefer it verbatim so callers that
	// already hold bytes don't double-marshal.
	if b, ok := v.([]byte); ok {
		raw = b
	}
	var decoded any
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.UseNumber() // preserve integer/float distinction deterministically
	if err := dec.Decode(&decoded); err != nil {
		return nil, err
	}
	var buf []byte
	buf, err = encodeCanonical(buf, decoded)
	if err != nil {
		return nil, err
	}
	return buf, nil
}

// encodeCanonical writes v to dst in canonical form (sorted object keys).
func encodeCanonical(dst []byte, v any) ([]byte, error) {
	switch t := v.(type) {
	case nil:
		return append(dst, []byte("null")...), nil
	case bool:
		if t {
			return append(dst, []byte("true")...), nil
		}
		return append(dst, []byte("false")...), nil
	case json.Number:
		return append(dst, []byte(t.String())...), nil
	case float64:
		b, err := json.Marshal(t)
		if err != nil {
			return dst, err
		}
		return append(dst, b...), nil
	case string:
		b, err := json.Marshal(t)
		if err != nil {
			return dst, err
		}
		return append(dst, b...), nil
	case []any:
		dst = append(dst, '[')
		for i, el := range t {
			if i > 0 {
				dst = append(dst, ',')
			}
			var err error
			dst, err = encodeCanonical(dst, el)
			if err != nil {
				return dst, err
			}
		}
		dst = append(dst, ']')
		return dst, nil
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		dst = append(dst, '{')
		for i, k := range keys {
			if i > 0 {
				dst = append(dst, ',')
			}
			kb, err := json.Marshal(k)
			if err != nil {
				return dst, err
			}
			dst = append(dst, kb...)
			dst = append(dst, ':')
			dst, err = encodeCanonical(dst, t[k])
			if err != nil {
				return dst, err
			}
		}
		dst = append(dst, '}')
		return dst, nil
	default:
		// Fall back to encoding/json for unknown types; this should never
		// happen with UseNumber-decoded inputs but keeps us robust.
		b, err := json.Marshal(t)
		if err != nil {
			return dst, err
		}
		return append(dst, b...), nil
	}
}
