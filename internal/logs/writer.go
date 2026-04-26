package logs

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/KLIXPERT-io/dataforseo-cli/internal/config"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/errs"
)

// Default rotation knobs per FR-041.
const (
	// MaxBytes is the per-file size cap. Once a write would push the
	// active log past this, we rotate (via rename) and start fresh.
	MaxBytes int64 = 10 * 1024 * 1024 // 10MB

	// MaxFiles is the number of rotated files retained alongside the
	// active log. requests.log + .1..MaxFiles. The .MaxFiles+1 file is
	// dropped on rotate.
	MaxFiles = 5

	// Filename is the active-log basename. Rotated files are
	// "<Filename>.1" .. "<Filename>.MaxFiles".
	Filename = "requests.log"

	dirPerm  fs.FileMode = 0o700
	filePerm fs.FileMode = 0o600
)

// envOff is the env var checked by the production Writer. Setting it to "1"
// forces every Write to no-op. The sibling `--log-off` flag wiring will
// either set this env var or call WithDisabled on the request context.
const envOff = "DFSEO_LOG_OFF"

// Writer is the public interface. The httpclient and synthesizer hold a
// non-nil Writer (which may be a no-op) so call sites don't need to
// nil-check.
type Writer interface {
	// Write persists e to the underlying log. Errors are absorbed inside
	// the implementation (telemetry never blocks real work). ctx is
	// inspected for invocation-scoped disabling via WithDisabled.
	Write(ctx context.Context, e Entry)
}

// FileWriter is the production rotated JSONL writer. It is safe for
// concurrent use across goroutines (the CLI is single-process but
// long-running invocations may dispatch parallel tasks).
type FileWriter struct {
	dir      string
	maxBytes int64
	maxFiles int

	mu sync.Mutex
}

// New returns a FileWriter rooted at <config-dir>/logs/. The directory is
// created lazily on first Write — constructing the writer never touches
// the filesystem so test fixtures can pre-populate the dir without races.
func New() (*FileWriter, error) {
	cfgDir, err := config.Dir()
	if err != nil {
		return nil, err
	}
	return NewIn(filepath.Join(cfgDir, "logs"))
}

// NewIn returns a FileWriter rooted at the given directory. Used in tests
// (with t.TempDir) to keep writes off the real ~/.config/dfseo path.
func NewIn(dir string) (*FileWriter, error) {
	if dir == "" {
		return nil, errs.NewFS("logs: empty directory")
	}
	return &FileWriter{
		dir:      dir,
		maxBytes: MaxBytes,
		maxFiles: MaxFiles,
	}, nil
}

// SetMaxBytes overrides the rotation threshold. Tests use small values to
// avoid writing 10MB to verify rollover.
func (w *FileWriter) SetMaxBytes(n int64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if n > 0 {
		w.maxBytes = n
	}
}

// SetMaxFiles overrides the retention count. Tests use small values to
// verify the oldest is dropped.
func (w *FileWriter) SetMaxFiles(n int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if n >= 0 {
		w.maxFiles = n
	}
}

// Dir returns the resolved log directory.
func (w *FileWriter) Dir() string { return w.dir }

// ActivePath is the absolute path of the current (un-rotated) log file.
func (w *FileWriter) ActivePath() string {
	return filepath.Join(w.dir, Filename)
}

// Write appends e as a JSON line. All errors are absorbed — see package
// doc on why.
func (w *FileWriter) Write(ctx context.Context, e Entry) {
	if globallyDisabled(ctx) {
		return
	}

	line, err := e.MarshalLine()
	if err != nil {
		return // drop malformed entries silently
	}
	line = append(line, '\n')

	w.mu.Lock()
	defer w.mu.Unlock()

	if err := os.MkdirAll(w.dir, dirPerm); err != nil {
		return
	}

	path := w.ActivePath()
	// Rotate if the next write would push us past the cap. We check
	// pre-write so a single huge line still lands in the freshly-rotated
	// file (instead of creating a partial line in the old one).
	if size, ok := fileSize(path); ok && size+int64(len(line)) > w.maxBytes {
		if err := w.rotate(); err != nil {
			// rotate failed: still try to append, better to grow over the
			// cap than to drop telemetry.
			_ = err
		}
	}

	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, filePerm)
	if err != nil {
		return
	}
	_, _ = f.Write(line)
	_ = f.Close()
}

// rotate shifts requests.log → .1, .1 → .2, ... dropping the oldest. A
// missing intermediate file is fine (errors.Is fs.ErrNotExist) and we
// simply skip that step. Caller holds w.mu.
func (w *FileWriter) rotate() error {
	if w.maxFiles < 1 {
		// No retention requested; just truncate the active file.
		return os.Truncate(w.ActivePath(), 0)
	}

	// Walk from the oldest backwards: drop the would-be-(MaxFiles+1)
	// file, then shift each existing rotated file down by one slot.
	oldest := w.rotatedPath(w.maxFiles)
	if err := os.Remove(oldest); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	for i := w.maxFiles - 1; i >= 1; i-- {
		from := w.rotatedPath(i)
		to := w.rotatedPath(i + 1)
		if err := renameIfExists(from, to); err != nil {
			return err
		}
	}
	// Active → .1 (only if the active file actually exists; on the very
	// first rotate it always does, but defensive).
	if err := renameIfExists(w.ActivePath(), w.rotatedPath(1)); err != nil {
		return err
	}
	return nil
}

// rotatedPath returns the path for the n-th rotated file. n=1 is the most
// recent rotated, n=MaxFiles is the oldest.
func (w *FileWriter) rotatedPath(n int) string {
	return filepath.Join(w.dir, Filename+"."+strconv.Itoa(n))
}

// renameIfExists tolerates a missing source file.
func renameIfExists(from, to string) error {
	if _, err := os.Stat(from); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	return os.Rename(from, to)
}

// fileSize reports the active log size; ok=false for a missing file.
func fileSize(path string) (int64, bool) {
	st, err := os.Stat(path)
	if err != nil {
		return 0, false
	}
	return st.Size(), true
}

// globallyDisabled returns true when either the env var or the context
// flag is set.
func globallyDisabled(ctx context.Context) bool {
	if IsDisabled(ctx) {
		return true
	}
	return os.Getenv(envOff) == "1"
}

// NoopWriter is a Writer that drops every entry. The default in tests so
// existing fixtures don't accidentally write to the user's real config dir.
type NoopWriter struct{}

// Write implements Writer.
func (NoopWriter) Write(_ context.Context, _ Entry) {}

// Now is a small clock seam so callers can pin Entry.TS in tests without
// re-implementing time.Now plumbing in every package. Production code
// should pass time.Now().UTC().
func Now() time.Time { return time.Now().UTC() }

// SizeOf is a tiny helper for callers stamping Entry.SizeBytes from a
// []byte body. Kept here so the field name doesn't drift.
func SizeOf(body []byte) int64 { return int64(len(body)) }

// FormatTS formats t in the canonical RFC 3339 second-precision shape we
// emit, used by the reader's stats output for consistency.
func FormatTS(t time.Time) string { return t.UTC().Format(time.RFC3339) }

// ListFiles returns absolute paths of the active log followed by the
// rotated files in newest-first order. Missing files are skipped. Used by
// the reader to walk a logical "tail" across rotation boundaries.
func (w *FileWriter) ListFiles() []string {
	out := []string{}
	if _, ok := fileSize(w.ActivePath()); ok {
		out = append(out, w.ActivePath())
	}
	for i := 1; i <= w.maxFiles; i++ {
		p := w.rotatedPath(i)
		if _, ok := fileSize(p); ok {
			out = append(out, p)
		}
	}
	return out
}

// EnsureDir creates the log directory (0700) if missing. Production code
// rarely needs this — Write does it lazily — but the reader uses it so
// `dfseo logs tail` on a fresh install doesn't error on a missing dir.
func (w *FileWriter) EnsureDir() error {
	if err := os.MkdirAll(w.dir, dirPerm); err != nil {
		return errs.NewFS(fmt.Sprintf("logs: mkdir %q: %v", w.dir, err))
	}
	return nil
}
