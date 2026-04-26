package logs

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestReader_TailReturnsLastN(t *testing.T) {
	w := newTestWriter(t)
	ctx := context.Background()
	for i := 0; i < 10; i++ {
		e := sampleEntry(i)
		e.LatencyMS = int64(100 + i)
		w.Write(ctx, e)
	}

	got, err := Tail(w.ListFiles(), 3)
	if err != nil {
		t.Fatalf("Tail: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("len = %d, want 3: %+v", len(got), got)
	}
	// Tail returns oldest-first within the window. The last 3 written
	// were i=7,8,9 → latencies 107/108/109.
	want := []int64{107, 108, 109}
	for i, e := range got {
		if e.LatencyMS != want[i] {
			t.Errorf("got[%d].LatencyMS = %d, want %d", i, e.LatencyMS, want[i])
		}
	}
}

func TestReader_TailAcrossRotations(t *testing.T) {
	w := newTestWriter(t)
	w.SetMaxBytes(50) // force rotation each write
	ctx := context.Background()
	for i := 0; i < 5; i++ {
		w.Write(ctx, sampleEntry(i))
	}

	got, err := Tail(w.ListFiles(), 4)
	if err != nil {
		t.Fatalf("Tail: %v", err)
	}
	if len(got) != 4 {
		t.Fatalf("len = %d, want 4 (last 4 across files)", len(got))
	}
	// Last 4 written: i=1..4 → latencies 121,122,123,124.
	for i, want := range []int64{121, 122, 123, 124} {
		if got[i].LatencyMS != want {
			t.Errorf("got[%d].LatencyMS = %d, want %d", i, got[i].LatencyMS, want)
		}
	}
}

func TestReader_TailEmptyFiles(t *testing.T) {
	w := newTestWriter(t)
	got, err := Tail(w.ListFiles(), 50)
	if err != nil {
		t.Fatalf("Tail: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("expected empty tail on never-written log, got %d", len(got))
	}
}

func TestReader_TailToleratesCorruptLines(t *testing.T) {
	w := newTestWriter(t)
	if err := w.EnsureDir(); err != nil {
		t.Fatal(err)
	}
	// Pre-seed a mix of good + corrupt lines.
	good := Entry{
		TS: time.Now().UTC(), Cmd: "x", Env: "live",
		Endpoint: "x", Cache: CacheMiss, Credits: 0.001,
		LatencyMS: 50, StatusCode: 200, SizeBytes: 10,
	}
	line, _ := good.MarshalLine()
	body := []byte(string(line) + "\n{not-json\n" + string(line) + "\n")
	if err := os.WriteFile(w.ActivePath(), body, 0o600); err != nil {
		t.Fatal(err)
	}

	got, err := Tail(w.ListFiles(), 10)
	if err != nil {
		t.Fatalf("Tail: %v", err)
	}
	if len(got) != 2 {
		t.Errorf("expected 2 valid entries (corrupt line skipped), got %d", len(got))
	}
}

func TestReader_AggregateCounts(t *testing.T) {
	w := newTestWriter(t)
	ctx := context.Background()

	mix := []Entry{
		{Cache: CacheHit, Env: "live", Credits: 0, LatencyMS: 1, TS: time.Date(2026, 4, 25, 10, 0, 0, 0, time.UTC)},
		{Cache: CacheMiss, Env: "live", Credits: 0.002, LatencyMS: 100, TS: time.Date(2026, 4, 25, 10, 1, 0, 0, time.UTC)},
		{Cache: CacheMiss, Env: "live", Credits: 0.002, LatencyMS: 200, TS: time.Date(2026, 4, 25, 10, 2, 0, 0, time.UTC)},
		{Cache: CacheBypass, Env: "sandbox", Credits: 0.001, LatencyMS: 50, TS: time.Date(2026, 4, 25, 10, 3, 0, 0, time.UTC)},
	}
	for _, e := range mix {
		w.Write(ctx, e)
	}

	st, err := Aggregate(w.ListFiles())
	if err != nil {
		t.Fatalf("Aggregate: %v", err)
	}
	if st.Total != 4 {
		t.Errorf("Total = %d, want 4", st.Total)
	}
	if st.ByCache[CacheHit] != 1 || st.ByCache[CacheMiss] != 2 || st.ByCache[CacheBypass] != 1 {
		t.Errorf("ByCache = %v", st.ByCache)
	}
	if st.ByEnv["live"] != 3 || st.ByEnv["sandbox"] != 1 {
		t.Errorf("ByEnv = %v", st.ByEnv)
	}
	if st.TotalCredits != 0.005 {
		t.Errorf("TotalCredits = %v, want 0.005", st.TotalCredits)
	}
	// Latencies considered: 100, 200, 50 (cache hit ignored) → sorted 50,100,200
	// p50 nearest-rank = ceil(.5*3)=2 → 100; p95 = ceil(.95*3)=3 → 200.
	if st.LatencyP50 != 100 {
		t.Errorf("p50 = %d, want 100", st.LatencyP50)
	}
	if st.LatencyP95 != 200 {
		t.Errorf("p95 = %d, want 200", st.LatencyP95)
	}
	// Window
	if st.Earliest.IsZero() || st.Latest.IsZero() {
		t.Errorf("expected non-zero window, got %v..%v", st.Earliest, st.Latest)
	}
}

func TestReader_AggregateEmpty(t *testing.T) {
	w := newTestWriter(t)
	st, err := Aggregate(w.ListFiles())
	if err != nil {
		t.Fatalf("Aggregate: %v", err)
	}
	if st.Total != 0 || st.LatencyP50 != 0 || st.LatencyP95 != 0 {
		t.Errorf("expected zero stats on empty log, got %+v", st)
	}
}

func TestReader_PercentileNearestRank(t *testing.T) {
	xs := []int64{10, 20, 30, 40, 50, 60, 70, 80, 90, 100}
	if got := percentile(xs, 50); got != 50 {
		t.Errorf("p50 = %d, want 50", got)
	}
	if got := percentile(xs, 95); got != 100 {
		t.Errorf("p95 = %d, want 100", got)
	}
	if got := percentile(nil, 50); got != 0 {
		t.Errorf("p50(nil) = %d, want 0", got)
	}
}

func TestReader_TailZeroN(t *testing.T) {
	w := newTestWriter(t)
	w.Write(context.Background(), sampleEntry(1))
	got, err := Tail(w.ListFiles(), 0)
	if err != nil {
		t.Fatalf("Tail: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("Tail(0) should return empty, got %d entries", len(got))
	}
}

func TestReader_FilesPathStable(t *testing.T) {
	// Sanity: ListFiles should include ActivePath when present.
	w := newTestWriter(t)
	w.Write(context.Background(), sampleEntry(1))
	files := w.ListFiles()
	if len(files) == 0 || filepath.Base(files[0]) != Filename {
		t.Errorf("ListFiles[0] = %v, want suffix %q", files, Filename)
	}
}
