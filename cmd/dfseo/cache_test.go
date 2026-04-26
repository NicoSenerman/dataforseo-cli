package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KLIXPERT-io/dataforseo-cli/internal/cache"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/errs"
)

// seedCacheBody writes a body+meta pair under the FR-018 layout so
// resolveCacheBody has something to find. Returns the full hash.
func seedCacheBody(t *testing.T, root string, env cache.Env, category, hash string, body []byte) string {
	t.Helper()
	prefix := hash[:2]
	dir := filepath.Join(root, string(env), category, prefix)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	bodyPath := filepath.Join(dir, hash+".json")
	metaPath := filepath.Join(dir, hash+".meta.json")
	if err := os.WriteFile(bodyPath, body, 0o600); err != nil {
		t.Fatalf("write body: %v", err)
	}
	if err := os.WriteFile(metaPath, []byte(`{}`), 0o600); err != nil {
		t.Fatalf("write meta: %v", err)
	}
	return bodyPath
}

// makeHash returns a 64-char lowercase hex string deterministic per seed. The
// first two chars also match `seed[0:2]` so we can construct collision tests.
func makeHash(seed string) string {
	if len(seed) < 2 {
		seed = "ab" + seed
	}
	out := strings.Repeat("0", 64-len(seed)) + seed
	return out[len(out)-64:]
}

// TestCacheGet_FullHash exercises the fast path: a 64-char hash resolves to
// the body file regardless of TTL or category.
func TestCacheGet_FullHash(t *testing.T) {
	tmp := t.TempDir()
	root := filepath.Join(tmp, "cache")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	hash := strings.Repeat("a", 64)
	seedCacheBody(t, root, cache.EnvLive, "serp", hash, []byte(`{"hello":"world"}`))

	got, err := resolveCacheBody(root, hash)
	if err != nil {
		t.Fatalf("resolveCacheBody: %v", err)
	}
	if !strings.HasSuffix(got, hash+".json") {
		t.Fatalf("unexpected body path: %s", got)
	}
}

// TestCacheGet_PrefixMatch validates the unique-prefix branch + reports an
// error with all candidate hashes when the prefix is ambiguous.
func TestCacheGet_PrefixMatch(t *testing.T) {
	tmp := t.TempDir()
	root := filepath.Join(tmp, "cache")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	// Two hashes sharing the first 8 chars; different prefix2 because the
	// shard is the first 2 chars of the full hash.
	h1 := "abcdef12" + strings.Repeat("1", 56)
	h2 := "abcdef34" + strings.Repeat("2", 56)
	seedCacheBody(t, root, cache.EnvLive, "serp", h1, []byte(`one`))
	seedCacheBody(t, root, cache.EnvLive, "serp", h2, []byte(`two`))

	// "abcdef12" → unique match.
	got, err := resolveCacheBody(root, "abcdef12")
	if err != nil {
		t.Fatalf("unique prefix: %v", err)
	}
	if !strings.HasSuffix(got, h1+".json") {
		t.Fatalf("expected h1 path, got: %s", got)
	}

	// "abcdef" → ambiguous (both h1 and h2 share that prefix and that prefix2 shard "ab").
	_, err = resolveCacheBody(root, "abcdef")
	if err == nil {
		t.Fatal("expected ambiguous-prefix error")
	}
	e, ok := errs.AsDfseoError(err)
	if !ok || e.Kind != errs.KindUsage {
		t.Fatalf("expected KindUsage, got %T (%v)", err, err)
	}
	if !strings.Contains(e.StatusMessage, h1) || !strings.Contains(e.StatusMessage, h2) {
		t.Fatalf("expected both hashes in error, got: %s", e.StatusMessage)
	}
}

// TestCacheGet_PrefixTooShort rejects sub-6-char prefixes outright.
func TestCacheGet_PrefixTooShort(t *testing.T) {
	cmd := cacheGetCmd
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	err := runCacheGet(cmd, []string{"abc"})
	if err == nil {
		t.Fatal("expected too-short error")
	}
	e, _ := errs.AsDfseoError(err)
	if e == nil || e.Kind != errs.KindUsage {
		t.Fatalf("expected KindUsage, got %v", err)
	}
	if !strings.Contains(e.StatusMessage, "too short") {
		t.Fatalf("expected 'too short' text, got: %s", e.StatusMessage)
	}
}

// TestCacheGet_NonHexRejected ensures we don't waste IO on a clearly-bogus
// identifier (e.g. shell glob residue).
func TestCacheGet_NonHexRejected(t *testing.T) {
	cmd := cacheGetCmd
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	err := runCacheGet(cmd, []string{"GHIJKL"})
	if err == nil {
		t.Fatal("expected hex error")
	}
	e, _ := errs.AsDfseoError(err)
	if e == nil || e.Kind != errs.KindUsage {
		t.Fatalf("expected KindUsage, got %v", err)
	}
}

// TestCacheGet_Miss surfaces an FS error (exit 7) so callers can distinguish
// a real cache miss from a usage problem.
func TestCacheGet_Miss(t *testing.T) {
	tmp := t.TempDir()
	root := filepath.Join(tmp, "cache")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	_, err := resolveCacheBody(root, strings.Repeat("0", 64))
	if err == nil {
		t.Fatal("expected miss error")
	}
	e, _ := errs.AsDfseoError(err)
	if e == nil || e.Kind != errs.KindFS {
		t.Fatalf("expected KindFS, got %v", err)
	}
}
