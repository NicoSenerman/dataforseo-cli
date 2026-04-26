package tasks

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KLIXPERT-io/dataforseo-cli/internal/errs"
)

// newStore returns a Store rooted in t.TempDir.
func newStore(t *testing.T) *Store {
	t.Helper()
	s, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	return s
}

// sampleRecord is a Record with a nested Body to exercise round-trip
// fidelity for non-trivial payloads.
func sampleRecord(id string, submitted time.Time) Record {
	return Record{
		ID:          id,
		Endpoint:    "serp/google/organic/task_post",
		SubmittedAt: submitted,
		Body: map[string]any{
			"keyword":       "claude code",
			"location_code": float64(2840), // float64 because JSON numbers decode as float64
			"language_code": "en",
			"tags":          []any{"a", "b", "c"},
			"nested": map[string]any{
				"depth":     float64(2),
				"recursive": true,
				"more":      []any{map[string]any{"k": "v"}},
			},
		},
	}
}

func TestNewStore_CreatesDir(t *testing.T) {
	root := filepath.Join(t.TempDir(), "nested", "tasks")
	s, err := NewStore(root)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	if s.Dir() != root {
		t.Fatalf("Dir() = %q, want %q", s.Dir(), root)
	}
	info, err := os.Stat(root)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if !info.IsDir() {
		t.Fatalf("expected dir at %q", root)
	}
	// dir should be 0700 (best-effort: macOS/Linux honor this).
	if perm := info.Mode().Perm(); perm != 0o700 {
		t.Fatalf("dir perm = %o, want 0700", perm)
	}
}

func TestNewStore_EmptyDirRejected(t *testing.T) {
	if _, err := NewStore(""); err == nil {
		t.Fatalf("expected error for empty dir")
	}
}

func TestPutGet_RoundTrip(t *testing.T) {
	s := newStore(t)
	want := sampleRecord("0123456789-1234-abcd", time.Date(2026, 4, 25, 10, 30, 0, 0, time.UTC))

	if err := s.Put(want); err != nil {
		t.Fatalf("Put: %v", err)
	}
	got, err := s.Get(want.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.ID != want.ID || got.Endpoint != want.Endpoint {
		t.Fatalf("scalar mismatch: got %+v want %+v", got, want)
	}
	if !got.SubmittedAt.Equal(want.SubmittedAt) {
		t.Fatalf("SubmittedAt mismatch: got %v want %v", got.SubmittedAt, want.SubmittedAt)
	}
	if !reflect.DeepEqual(got.Body, want.Body) {
		gb, _ := json.Marshal(got.Body)
		wb, _ := json.Marshal(want.Body)
		t.Fatalf("Body mismatch:\n got: %s\nwant: %s", gb, wb)
	}
}

func TestPut_NormalizesToUTC(t *testing.T) {
	s := newStore(t)
	loc, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		t.Skipf("zoneinfo missing: %v", err)
	}
	local := time.Date(2026, 4, 25, 3, 15, 0, 0, loc)
	r := sampleRecord("tz-test", local)
	if err := s.Put(r); err != nil {
		t.Fatalf("Put: %v", err)
	}
	got, err := s.Get(r.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.SubmittedAt.Location() != time.UTC {
		t.Fatalf("expected UTC after Put, got %v", got.SubmittedAt.Location())
	}
	if !got.SubmittedAt.Equal(local) {
		t.Fatalf("UTC normalization changed instant: got %v want %v", got.SubmittedAt, local)
	}
}

func TestPut_OverwritesExisting(t *testing.T) {
	s := newStore(t)
	r1 := sampleRecord("dup-id", time.Date(2026, 4, 25, 10, 0, 0, 0, time.UTC))
	r2 := r1
	r2.Endpoint = "backlinks/summary/task_post"

	if err := s.Put(r1); err != nil {
		t.Fatal(err)
	}
	if err := s.Put(r2); err != nil {
		t.Fatal(err)
	}
	got, err := s.Get("dup-id")
	if err != nil {
		t.Fatal(err)
	}
	if got.Endpoint != r2.Endpoint {
		t.Fatalf("overwrite failed: got endpoint %q", got.Endpoint)
	}
}

func TestList_SortsBySubmittedAtDesc(t *testing.T) {
	s := newStore(t)
	base := time.Date(2026, 4, 25, 9, 0, 0, 0, time.UTC)
	records := []Record{
		sampleRecord("aaa", base.Add(2*time.Hour)),
		sampleRecord("bbb", base),
		sampleRecord("ccc", base.Add(time.Hour)),
	}
	for _, r := range records {
		if err := s.Put(r); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("expected 3 records, got %d", len(got))
	}
	wantOrder := []string{"aaa", "ccc", "bbb"}
	for i, id := range wantOrder {
		if got[i].ID != id {
			t.Fatalf("List[%d].ID = %q, want %q (full: %+v)", i, got[i].ID, id, got)
		}
	}
}

func TestList_IgnoresNonJSONAndDotfiles(t *testing.T) {
	s := newStore(t)
	r := sampleRecord("real", time.Date(2026, 4, 25, 9, 0, 0, 0, time.UTC))
	if err := s.Put(r); err != nil {
		t.Fatal(err)
	}
	// Drop in noise: a non-JSON file, a dotfile, and a corrupt JSON.
	if err := os.WriteFile(filepath.Join(s.Dir(), "README.txt"), []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.Dir(), ".hidden.tmp"), []byte("ignore"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.Dir(), ".real.json.tmp"), []byte("{half"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.Dir(), "corrupt.json"), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(s.Dir(), "subdir"), 0o700); err != nil {
		t.Fatal(err)
	}

	got, err := s.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ID != "real" {
		t.Fatalf("expected only the valid record, got %+v", got)
	}
}

func TestList_EmptyDir(t *testing.T) {
	s := newStore(t)
	got, err := s.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("expected 0 records, got %d", len(got))
	}
}

func TestDelete_RemovesFile(t *testing.T) {
	s := newStore(t)
	r := sampleRecord("to-delete", time.Date(2026, 4, 25, 9, 0, 0, 0, time.UTC))
	if err := s.Put(r); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(r.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := os.Stat(s.Path(r.ID)); !os.IsNotExist(err) {
		t.Fatalf("file should have been removed, stat err=%v", err)
	}
	if _, err := s.Get(r.ID); err == nil {
		t.Fatalf("Get after Delete should error")
	}
}

func TestDelete_MissingReturnsFSError(t *testing.T) {
	s := newStore(t)
	err := s.Delete("does-not-exist")
	if err == nil {
		t.Fatalf("expected error deleting missing record")
	}
	e, ok := errs.AsDfseoError(err)
	if !ok {
		t.Fatalf("expected *errs.Error, got %T", err)
	}
	if e.Kind != errs.KindFS {
		t.Fatalf("expected KindFS, got %v", e.Kind)
	}
}

func TestGet_MissingReturnsFSError(t *testing.T) {
	s := newStore(t)
	_, err := s.Get("nope")
	if err == nil {
		t.Fatalf("expected error")
	}
	e, ok := errs.AsDfseoError(err)
	if !ok {
		t.Fatalf("expected *errs.Error, got %T", err)
	}
	if e.Kind != errs.KindFS {
		t.Fatalf("expected KindFS, got %v", e.Kind)
	}
	if !strings.Contains(e.StatusMessage, "nope") {
		t.Fatalf("error message should include id: %q", e.StatusMessage)
	}
}

func TestPut_AtomicNoTmpVisible(t *testing.T) {
	s := newStore(t)
	r := sampleRecord("atomic", time.Date(2026, 4, 25, 9, 0, 0, 0, time.UTC))
	if err := s.Put(r); err != nil {
		t.Fatal(err)
	}

	// Final file exists.
	if _, err := os.Stat(s.Path(r.ID)); err != nil {
		t.Fatalf("final file missing: %v", err)
	}

	// No leftover .<id>.json.tmp dot-tempfile.
	entries, err := os.ReadDir(s.Dir())
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".") && strings.HasSuffix(e.Name(), ".tmp") {
			t.Fatalf("stray tempfile after Put: %s", e.Name())
		}
	}
}

func TestPut_TmpInvisibleToList(t *testing.T) {
	s := newStore(t)
	// Simulate a half-written tempfile from a crashed Put — List must
	// ignore it.
	tmp := filepath.Join(s.Dir(), ".pending-id.json.tmp")
	if err := os.WriteFile(tmp, []byte(`{"id":"pending-id"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := s.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("List should ignore tempfile, got %+v", got)
	}
	if _, err := s.Get("pending-id"); err == nil {
		t.Fatalf("Get should not see a record that only exists as a .tmp")
	}
}

func TestPathTraversal_Rejected(t *testing.T) {
	s := newStore(t)

	cases := []struct {
		name string
		id   string
	}{
		{"empty", ""},
		{"forward-slash", "../foo"},
		{"backslash", `..\foo`},
		{"dotdot-only", ".."},
		{"absolute", "/etc/passwd"},
		{"nested", "subdir/foo"},
		{"trailing-dotdot", "id/.."},
		{"backslash-mid", `a\b`},
	}
	for _, tc := range cases {
		t.Run("Put/"+tc.name, func(t *testing.T) {
			err := s.Put(Record{ID: tc.id, SubmittedAt: time.Now()})
			if err == nil {
				t.Fatalf("expected usage error for id=%q", tc.id)
			}
			e, ok := errs.AsDfseoError(err)
			if !ok || e.Kind != errs.KindUsage {
				t.Fatalf("expected KindUsage, got %v (%T)", err, err)
			}
		})
		t.Run("Get/"+tc.name, func(t *testing.T) {
			_, err := s.Get(tc.id)
			if err == nil {
				t.Fatalf("expected usage error for id=%q", tc.id)
			}
			e, ok := errs.AsDfseoError(err)
			if !ok || e.Kind != errs.KindUsage {
				t.Fatalf("expected KindUsage, got %v", err)
			}
		})
		t.Run("Delete/"+tc.name, func(t *testing.T) {
			err := s.Delete(tc.id)
			if err == nil {
				t.Fatalf("expected usage error for id=%q", tc.id)
			}
			e, ok := errs.AsDfseoError(err)
			if !ok || e.Kind != errs.KindUsage {
				t.Fatalf("expected KindUsage, got %v", err)
			}
		})
	}
}

func TestPathTraversal_NoEscapeOnDisk(t *testing.T) {
	// Belt-and-braces: even if validateID were buggy, ensure no file ever
	// lands outside the store directory in the cases we care about.
	root := t.TempDir()
	storeDir := filepath.Join(root, "store")
	s, err := NewStore(storeDir)
	if err != nil {
		t.Fatal(err)
	}
	// Put with a traversal id should fail; nothing must exist outside
	// storeDir afterwards.
	_ = s.Put(Record{ID: "../escapee", SubmittedAt: time.Now()})

	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() != "store" {
			t.Fatalf("file escaped store dir: %s", e.Name())
		}
	}
}

func TestConcurrent_PutDifferentIDs(t *testing.T) {
	s := newStore(t)
	const n = 32
	var wg sync.WaitGroup
	errCh := make(chan error, n)

	base := time.Date(2026, 4, 25, 9, 0, 0, 0, time.UTC)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			id := "id-" + itoa(i)
			r := Record{
				ID:          id,
				Endpoint:    "serp/google/organic/task_post",
				SubmittedAt: base.Add(time.Duration(i) * time.Second),
				Body:        map[string]any{"i": float64(i)},
			}
			if err := s.Put(r); err != nil {
				errCh <- err
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Errorf("concurrent Put: %v", err)
	}

	got, err := s.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != n {
		t.Fatalf("expected %d records, got %d", n, len(got))
	}
}

func TestPath_ReturnsExpected(t *testing.T) {
	s := newStore(t)
	want := filepath.Join(s.Dir(), "abc.json")
	if got := s.Path("abc"); got != want {
		t.Fatalf("Path = %q, want %q", got, want)
	}
}

// itoa avoids strconv to keep the test file dependency-free.
func itoa(i int) string {
	b, _ := json.Marshal(i)
	return string(b)
}
