package cache

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// newTestStore returns a Store rooted in t.TempDir with a fake clock whose
// value can be advanced by the returned `setNow` helper.
func newTestStore(t *testing.T) (*Store, *time.Time) {
	t.Helper()
	now := time.Date(2026, 4, 24, 12, 0, 0, 0, time.UTC)
	pinned := now
	opts := Options{
		Root:       t.TempDir(),
		DefaultTTL: time.Hour,
		Clock:      func() time.Time { return pinned },
	}
	s, err := New(opts)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	// Replace the clock with one that reads a captured pointer so tests can
	// advance time without re-creating the store.
	s.opts.Clock = func() time.Time { return pinned }
	return s, &pinned
}

func TestCanonicalJSON_StableAcrossKeyOrder(t *testing.T) {
	a := map[string]any{"b": 1, "a": 2, "c": map[string]any{"z": 9, "y": 8}}
	b := map[string]any{"c": map[string]any{"y": 8, "z": 9}, "a": 2, "b": 1}

	ca, err := canonicalJSON(a)
	if err != nil {
		t.Fatalf("canonicalJSON(a): %v", err)
	}
	cb, err := canonicalJSON(b)
	if err != nil {
		t.Fatalf("canonicalJSON(b): %v", err)
	}
	if string(ca) != string(cb) {
		t.Fatalf("canonicalJSON mismatch:\n a=%s\n b=%s", ca, cb)
	}
}

func TestCanonicalJSON_NilBody(t *testing.T) {
	b, err := canonicalJSON(nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(b) != 0 {
		t.Fatalf("expected empty bytes, got %q", b)
	}
}

func TestDeriveKey_Deterministic(t *testing.T) {
	k1, err := DeriveKey(EnvLive, "POST", "/v3/serp/google/organic/live/regular",
		map[string]any{"keyword": "hi", "location_code": 2840})
	if err != nil {
		t.Fatal(err)
	}
	k2, err := DeriveKey(EnvLive, "post", "/v3/serp/google/organic/live/regular",
		map[string]any{"location_code": 2840, "keyword": "hi"})
	if err != nil {
		t.Fatal(err)
	}
	if k1 != k2 {
		t.Fatalf("expected reordered-body keys to match:\n k1=%s\n k2=%s", k1, k2)
	}
}

func TestDeriveKey_EnvNamespacesSeparate(t *testing.T) {
	body := map[string]any{"keyword": "x"}
	live, _ := DeriveKey(EnvLive, "POST", "/p", body)
	sand, _ := DeriveKey(EnvSandbox, "POST", "/p", body)
	if live == sand {
		t.Fatalf("live and sandbox keys must differ for identical request")
	}
}

func TestPutLookup_HitThenTTLExpiry(t *testing.T) {
	s, now := newTestStore(t)

	key, err := DeriveKey(EnvLive, "POST", "/p", map[string]any{"k": 1})
	if err != nil {
		t.Fatal(err)
	}

	body := []byte(`{"ok":true}`)
	if err := s.Put(key, EnvLive, "serp", "POST", "/p", body, time.Hour, map[string]any{"k": 1}); err != nil {
		t.Fatalf("Put: %v", err)
	}

	ent, ok, err := s.Lookup(key, EnvLive)
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}
	if !ok {
		t.Fatalf("expected hit")
	}
	if string(ent.Body) != string(body) {
		t.Fatalf("body mismatch: got %q", ent.Body)
	}
	if ent.Env != EnvLive || ent.Category != "serp" {
		t.Fatalf("meta mismatch: %+v", ent)
	}

	// Advance clock past TTL.
	*now = now.Add(2 * time.Hour)
	if _, ok, _ := s.Lookup(key, EnvLive); ok {
		t.Fatalf("expected miss after TTL expiry")
	}
}

func TestPut_TTLZeroIsNoOp(t *testing.T) {
	s, _ := newTestStore(t)
	key, _ := DeriveKey(EnvLive, "POST", "/p", nil)

	if err := s.Put(key, EnvLive, "serp", "POST", "/p", []byte("x"), 0, nil); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := s.Lookup(key, EnvLive); ok {
		t.Fatalf("Put(ttl=0) should not write")
	}
}

func TestPut_NegativeTTLUsesDefault(t *testing.T) {
	s, _ := newTestStore(t)
	key, _ := DeriveKey(EnvLive, "POST", "/p", nil)

	if err := s.Put(key, EnvLive, "serp", "POST", "/p", []byte("x"), -1, nil); err != nil {
		t.Fatal(err)
	}
	ent, ok, err := s.Lookup(key, EnvLive)
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatalf("expected hit after negative-ttl put")
	}
	// DefaultTTL was 1h (test fixture) so expiry is ~1h out.
	if d := ent.TTLExpiresAt.Sub(ent.CachedAt); d != time.Hour {
		t.Fatalf("expected default 1h ttl, got %v", d)
	}
}

func TestLookup_NamespaceIsolation(t *testing.T) {
	s, _ := newTestStore(t)

	// Force the same key bytes into both namespaces by bypassing DeriveKey
	// and writing directly. This exercises the on-disk + meta-env check.
	rawKey := Key(strings.Repeat("ab", 32)) // 64 hex chars
	if err := s.Put(rawKey, EnvSandbox, "serp", "POST", "/p", []byte("sand"), time.Hour, nil); err != nil {
		t.Fatal(err)
	}
	// Live namespace lookup must miss even though the key bytes exist on disk
	// under sandbox/.
	if _, ok, _ := s.Lookup(rawKey, EnvLive); ok {
		t.Fatalf("live Lookup must not see sandbox Put (FR-021)")
	}
	// Sandbox still hits.
	if _, ok, _ := s.Lookup(rawKey, EnvSandbox); !ok {
		t.Fatalf("sandbox Lookup should hit its own Put")
	}
}

func TestDeriveKey_EnvInKey(t *testing.T) {
	// Even if env weren't part of the path, the key itself must differ per env.
	body := map[string]any{"k": "v"}
	lk, _ := DeriveKey(EnvLive, "POST", "/p", body)
	sk, _ := DeriveKey(EnvSandbox, "POST", "/p", body)
	if lk == sk {
		t.Fatalf("key must be env-namespaced at hash level")
	}
}

func TestClean_RemovesExpired(t *testing.T) {
	s, now := newTestStore(t)

	key, _ := DeriveKey(EnvLive, "POST", "/p", map[string]any{"a": 1})
	if err := s.Put(key, EnvLive, "serp", "POST", "/p", []byte("x"), time.Hour, nil); err != nil {
		t.Fatal(err)
	}

	// Advance past TTL and Clean.
	*now = now.Add(2 * time.Hour)
	rep, err := s.Clean()
	if err != nil {
		t.Fatal(err)
	}
	if rep.ExpiredDeleted != 1 {
		t.Fatalf("expected 1 expired, got %d", rep.ExpiredDeleted)
	}
}

func TestClean_LRUEvictsOldestByCount(t *testing.T) {
	now := time.Date(2026, 4, 24, 12, 0, 0, 0, time.UTC)
	pinned := now
	s, err := New(Options{
		Root:         t.TempDir(),
		DefaultTTL:   time.Hour,
		MaxEntries:   3,
		EvictTo:      2,
		MaxBytes:     1 << 40, // disable byte cap
		EvictToBytes: 1 << 40,
		Clock:        func() time.Time { return pinned },
	})
	if err != nil {
		t.Fatal(err)
	}

	// Insert 5 entries with increasing mtimes via advancing clock.
	keys := make([]Key, 5)
	for i := 0; i < 5; i++ {
		k, _ := DeriveKey(EnvLive, "POST", "/p", map[string]any{"i": i})
		keys[i] = k
		if err := s.Put(k, EnvLive, "serp", "POST", "/p", []byte("x"), time.Hour, nil); err != nil {
			t.Fatal(err)
		}
		pinned = pinned.Add(time.Minute)
		// Force mtime to reflect the fake clock so LRU ordering is deterministic.
		resolved, _ := s.resolveFromKey(k, EnvLive)
		if resolved != "" {
			_ = os.Chtimes(resolved, pinned, pinned)
		}
	}

	rep, err := s.Clean()
	if err != nil {
		t.Fatal(err)
	}
	if rep.EvictedForCount != 3 {
		t.Fatalf("expected 3 evicted for count (5 - EvictTo=2), got %d", rep.EvictedForCount)
	}

	// Oldest 3 gone, newest 2 remain.
	for i := 0; i < 3; i++ {
		if _, ok, _ := s.Lookup(keys[i], EnvLive); ok {
			t.Fatalf("key %d should have been evicted", i)
		}
	}
	for i := 3; i < 5; i++ {
		if _, ok, _ := s.Lookup(keys[i], EnvLive); !ok {
			t.Fatalf("key %d should still be present", i)
		}
	}
}

func TestClean_LRUEvictsByBytes(t *testing.T) {
	now := time.Date(2026, 4, 24, 12, 0, 0, 0, time.UTC)
	pinned := now
	s, err := New(Options{
		Root:         t.TempDir(),
		DefaultTTL:   time.Hour,
		MaxEntries:   1_000_000, // disable count cap
		EvictTo:      1_000_000,
		MaxBytes:     1500,
		EvictToBytes: 1000,
		Clock:        func() time.Time { return pinned },
	})
	if err != nil {
		t.Fatal(err)
	}

	// 4 entries at 600 bytes each → 2400 total, exceeds MaxBytes=1500.
	// Evict-to-bytes=1000 means we must drop until total ≤ 1000, i.e. at most
	// one 600-byte entry remains.
	big := make([]byte, 600)
	keys := make([]Key, 4)
	for i := 0; i < 4; i++ {
		k, _ := DeriveKey(EnvLive, "POST", "/p", map[string]any{"i": i})
		keys[i] = k
		if err := s.Put(k, EnvLive, "serp", "POST", "/p", big, time.Hour, nil); err != nil {
			t.Fatal(err)
		}
		pinned = pinned.Add(time.Minute)
		resolved, _ := s.resolveFromKey(k, EnvLive)
		_ = os.Chtimes(resolved, pinned, pinned)
	}

	rep, err := s.Clean()
	if err != nil {
		t.Fatal(err)
	}
	if rep.EvictedForBytes < 3 {
		t.Fatalf("expected ≥3 evicted for bytes, got %d", rep.EvictedForBytes)
	}

	// Newest survives.
	if _, ok, _ := s.Lookup(keys[3], EnvLive); !ok {
		t.Fatalf("newest entry should remain")
	}
}

func TestPut_AtomicBodyAndMeta(t *testing.T) {
	s, _ := newTestStore(t)
	key, _ := DeriveKey(EnvLive, "POST", "/p", nil)

	if err := s.Put(key, EnvLive, "serp", "POST", "/p", []byte(`{"a":1}`), time.Hour, nil); err != nil {
		t.Fatal(err)
	}
	resolved, err := s.resolveFromKey(key, EnvLive)
	if err != nil {
		t.Fatal(err)
	}
	if resolved == "" {
		t.Fatalf("meta file not found after Put")
	}
	bodyPath := strings.TrimSuffix(resolved, ".meta.json") + ".json"
	if _, err := os.Stat(bodyPath); err != nil {
		t.Fatalf("body file missing: %v", err)
	}

	// No stray tmp files should remain alongside.
	dir := filepath.Dir(resolved)
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".tmp-") {
			t.Fatalf("stray tempfile left behind: %s", e.Name())
		}
	}
}

func TestConcurrent_PutLookupSmoke(t *testing.T) {
	s, _ := newTestStore(t)

	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			k, _ := DeriveKey(EnvLive, "POST", "/p", map[string]any{"i": i})
			body := []byte(`{"i":` + intToStr(i) + `}`)
			if err := s.Put(k, EnvLive, "serp", "POST", "/p", body, time.Hour, nil); err != nil {
				t.Errorf("Put: %v", err)
				return
			}
			_, _, err := s.Lookup(k, EnvLive)
			if err != nil {
				t.Errorf("Lookup: %v", err)
			}
		}(i)
	}
	wg.Wait()

	// Basic sanity: at least one hit counter incremented.
	st, err := s.Stats()
	if err != nil {
		t.Fatal(err)
	}
	if st.Entries < 1 {
		t.Fatalf("expected entries after concurrent puts, got %d", st.Entries)
	}
}

func TestStats_PersistedCounters(t *testing.T) {
	now := time.Date(2026, 4, 24, 12, 0, 0, 0, time.UTC)
	root := t.TempDir()
	s1, err := New(Options{Root: root, DefaultTTL: time.Hour, Clock: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}

	key, _ := DeriveKey(EnvLive, "POST", "/p", nil)
	if err := s1.Put(key, EnvLive, "serp", "POST", "/p", []byte("x"), time.Hour, nil); err != nil {
		t.Fatal(err)
	}
	// One hit + one miss.
	_, _, _ = s1.Lookup(key, EnvLive)
	_, _, _ = s1.Lookup(Key(strings.Repeat("f", 64)), EnvLive)

	st, err := s1.Stats()
	if err != nil {
		t.Fatal(err)
	}
	if st.Hits != 1 || st.Misses != 1 {
		t.Fatalf("counters wrong: hits=%d misses=%d", st.Hits, st.Misses)
	}

	// Re-open a fresh Store on the same root — counters should persist.
	s2, err := New(Options{Root: root, DefaultTTL: time.Hour, Clock: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	if h := s2.hits.Load(); h != 1 {
		t.Fatalf("expected persisted hits=1, got %d", h)
	}
	if m := s2.misses.Load(); m != 1 {
		t.Fatalf("expected persisted misses=1, got %d", m)
	}
}

func TestStats_ResetCounters(t *testing.T) {
	s, _ := newTestStore(t)
	key, _ := DeriveKey(EnvLive, "POST", "/p", nil)
	_ = s.Put(key, EnvLive, "serp", "POST", "/p", []byte("x"), time.Hour, nil)
	_, _, _ = s.Lookup(key, EnvLive)

	if err := s.ResetCounters(); err != nil {
		t.Fatal(err)
	}
	if s.hits.Load() != 0 || s.misses.Load() != 0 {
		t.Fatalf("counters not reset")
	}
}

func TestCountersCorruption_SilentlyReset(t *testing.T) {
	s, _ := newTestStore(t)
	// Seed a counter
	s.hits.Add(5)
	_ = s.saveCounters(time.Now())

	// Corrupt the file.
	if err := os.WriteFile(s.countersPath(), []byte("not json {{{"), 0o600); err != nil {
		t.Fatal(err)
	}
	// New Store reading this root must not error.
	s2, err := New(Options{Root: filepath.Dir(s.root), DefaultTTL: time.Hour})
	if err != nil {
		t.Fatalf("New on corrupt counters must not error: %v", err)
	}
	if s2.hits.Load() != 0 {
		t.Fatalf("corrupt counters should reset to 0")
	}
}

func TestDelete(t *testing.T) {
	s, _ := newTestStore(t)
	key, _ := DeriveKey(EnvLive, "POST", "/p", nil)
	_ = s.Put(key, EnvLive, "serp", "POST", "/p", []byte("x"), time.Hour, nil)

	if err := s.Delete(key, EnvLive); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := s.Lookup(key, EnvLive); ok {
		t.Fatalf("entry not deleted")
	}
	// Delete on missing is a no-op.
	if err := s.Delete(key, EnvLive); err != nil {
		t.Fatalf("Delete of missing should not error: %v", err)
	}
}

func TestGC_RespectsBudget(t *testing.T) {
	s, _ := newTestStore(t)
	// GC with zero budget still runs one tick; just verify it doesn't panic
	// or error on an empty cache.
	s.opts.GCBudget = time.Nanosecond
	if _, err := s.GC(); err != nil {
		t.Fatalf("GC: %v", err)
	}
}

func TestStats_PerEnvSplit(t *testing.T) {
	s, _ := newTestStore(t)
	lk, _ := DeriveKey(EnvLive, "POST", "/p", map[string]any{"k": "l"})
	sk, _ := DeriveKey(EnvSandbox, "POST", "/p", map[string]any{"k": "s"})
	_ = s.Put(lk, EnvLive, "serp", "POST", "/p", []byte("xx"), time.Hour, nil)
	_ = s.Put(sk, EnvSandbox, "serp", "POST", "/p", []byte("yyyy"), time.Hour, nil)

	st, err := s.Stats()
	if err != nil {
		t.Fatal(err)
	}
	if st.PerEnv[EnvLive].Entries != 1 {
		t.Fatalf("live entries = %d", st.PerEnv[EnvLive].Entries)
	}
	if st.PerEnv[EnvSandbox].Entries != 1 {
		t.Fatalf("sandbox entries = %d", st.PerEnv[EnvSandbox].Entries)
	}
	if st.PerEnv[EnvLive].Bytes != 2 || st.PerEnv[EnvSandbox].Bytes != 4 {
		t.Fatalf("byte split wrong: %+v", st.PerEnv)
	}
	if st.Entries != 2 {
		t.Fatalf("total entries = %d", st.Entries)
	}
}

// intToStr is a trivial helper to avoid pulling strconv into the main test
// body (which is mostly table-free).
func intToStr(i int) string {
	b, _ := json.Marshal(i)
	return string(b)
}
