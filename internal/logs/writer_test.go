package logs

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// newTestWriter wires a FileWriter in t.TempDir with a small max so
// rollover can be exercised in milliseconds.
func newTestWriter(t *testing.T) *FileWriter {
	t.Helper()
	w, err := NewIn(filepath.Join(t.TempDir(), "logs"))
	if err != nil {
		t.Fatalf("NewIn: %v", err)
	}
	return w
}

func sampleEntry(i int) Entry {
	return Entry{
		TS:         time.Date(2026, 4, 25, 12, 0, i, 0, time.UTC),
		Cmd:        "serp google organic live",
		Env:        "live",
		Endpoint:   "serp/google/organic/live/regular",
		Cache:      CacheMiss,
		Credits:    0.002,
		LatencyMS:  int64(120 + i),
		StatusCode: 200,
		SizeBytes:  4096,
	}
}

func TestWriter_WriteAppendsLine(t *testing.T) {
	w := newTestWriter(t)
	ctx := context.Background()

	w.Write(ctx, sampleEntry(1))
	w.Write(ctx, sampleEntry(2))

	data, err := os.ReadFile(w.ActivePath())
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("want 2 lines, got %d: %q", len(lines), data)
	}
	if !strings.Contains(lines[0], `"latency_ms":121`) {
		t.Errorf("line[0] missing expected latency: %s", lines[0])
	}
	if !strings.Contains(lines[1], `"latency_ms":122`) {
		t.Errorf("line[1] missing expected latency: %s", lines[1])
	}
}

func TestWriter_RotateAt10MB(t *testing.T) {
	w := newTestWriter(t)
	// Force a 200-byte cap so we can flip rotation with two ~100B lines.
	w.SetMaxBytes(200)

	ctx := context.Background()
	// Each sampleEntry serializes to ~ 175 bytes; the second one will
	// push the active file over 200B and force a rotate.
	w.Write(ctx, sampleEntry(1))
	w.Write(ctx, sampleEntry(2))

	// The active log should now hold only one entry (the second), and
	// requests.log.1 should hold the first.
	active, err := os.ReadFile(w.ActivePath())
	if err != nil {
		t.Fatalf("ReadFile active: %v", err)
	}
	if got := strings.Count(string(active), "\n"); got != 1 {
		t.Errorf("active lines = %d, want 1: %q", got, active)
	}

	rotated, err := os.ReadFile(filepath.Join(w.Dir(), Filename+".1"))
	if err != nil {
		t.Fatalf("ReadFile rotated: %v", err)
	}
	if got := strings.Count(string(rotated), "\n"); got != 1 {
		t.Errorf("rotated.1 lines = %d, want 1: %q", got, rotated)
	}
	if !strings.Contains(string(rotated), `"latency_ms":121`) {
		t.Errorf("rotated.1 missing first entry: %s", rotated)
	}
	if !strings.Contains(string(active), `"latency_ms":122`) {
		t.Errorf("active missing second entry: %s", active)
	}
}

func TestWriter_RetainsFiveOldestDropped(t *testing.T) {
	w := newTestWriter(t)
	w.SetMaxBytes(50) // tiny so each Write rotates

	ctx := context.Background()
	// Write 8 entries — we expect requests.log + .1..5 (oldest dropped),
	// total 6 files; the first two entries should be gone.
	for i := 0; i < 8; i++ {
		w.Write(ctx, sampleEntry(i))
	}

	files, err := os.ReadDir(w.Dir())
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}

	logCount := 0
	for _, f := range files {
		if strings.HasPrefix(f.Name(), Filename) {
			logCount++
		}
	}
	// requests.log + 5 rotated = 6
	if logCount != 6 {
		t.Errorf("log file count = %d, want 6: %v", logCount, files)
	}

	// requests.log.5 must exist (deepest retained), .6 must not.
	if _, err := os.Stat(filepath.Join(w.Dir(), Filename+".5")); err != nil {
		t.Errorf("requests.log.5 missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(w.Dir(), Filename+".6")); !os.IsNotExist(err) {
		t.Errorf("requests.log.6 should not exist (got err=%v)", err)
	}
}

func TestWriter_DisabledByEnv(t *testing.T) {
	t.Setenv(envOff, "1")
	w := newTestWriter(t)
	w.Write(context.Background(), sampleEntry(1))

	if _, err := os.Stat(w.ActivePath()); !os.IsNotExist(err) {
		t.Errorf("active log should not exist with %s=1, got err=%v", envOff, err)
	}
}

func TestWriter_DisabledByContext(t *testing.T) {
	w := newTestWriter(t)
	ctx := WithDisabled(context.Background())
	w.Write(ctx, sampleEntry(1))

	if _, err := os.Stat(w.ActivePath()); !os.IsNotExist(err) {
		t.Errorf("active log should not exist with disabled ctx, got err=%v", err)
	}
}

func TestWriter_NoopDoesNothing(t *testing.T) {
	// Just verify the no-op writer doesn't panic and satisfies the
	// interface — a zero-byte test, but it pins the public surface.
	var w Writer = NoopWriter{}
	w.Write(context.Background(), sampleEntry(1))
}

func TestWriter_RotateLastFileDroppedFirst(t *testing.T) {
	w := newTestWriter(t)
	w.SetMaxBytes(50)
	w.SetMaxFiles(2) // requests.log + .1 + .2

	ctx := context.Background()
	for i := 0; i < 5; i++ {
		w.Write(ctx, sampleEntry(i))
	}

	// We expect exactly 3 files (active + .1 + .2). The earliest two
	// entries are gone.
	for _, n := range []string{Filename, Filename + ".1", Filename + ".2"} {
		if _, err := os.Stat(filepath.Join(w.Dir(), n)); err != nil {
			t.Errorf("%s missing: %v", n, err)
		}
	}
	if _, err := os.Stat(filepath.Join(w.Dir(), Filename+".3")); !os.IsNotExist(err) {
		t.Errorf("%s should be dropped after rotation past MaxFiles", Filename+".3")
	}
}
