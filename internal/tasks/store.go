// Package tasks implements the persistent task-record store for the v0.5
// async-task feature (FR-025).
//
// The CLI submits long-running DataForSEO tasks "fire-and-forget" and
// persists a local record per task so the user can `dfseo task get <id>`
// later. Records are stored as one JSON file per task ID under a
// caller-provided directory (the cmd layer resolves
// ~/.config/dfseo/tasks via internal/config).
//
// On-disk layout (rooted at <dir>/):
//
//	<dir>/<id>.json   # one Record per file, json.MarshalIndent("", "  ")
//
// Files are written atomically: we write to a sibling tempfile
// (.<id>.json.tmp) and rename. Readers therefore see either the previous
// version or the new one — never a half-written file.
//
// IDs come from the DataForSEO API (task_post.tasks[].id) and are
// validated for path-traversal (no "/" "\" or ".." sequences) before any
// filesystem operation.
package tasks

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/KLIXPERT-io/dataforseo-cli/internal/errs"
)

const (
	dirPerm  = 0o700
	filePerm = 0o600
)

// Record is the persisted shape of a submitted task. The JSON form is
// human-readable on purpose — manual inspection and `rm -rf` of the
// directory should both be trivial (PRD §6).
//
// TaskGetPath is the v3 sub-path that `dfseo task get`/`task wait` should
// hit to retrieve the result; persisting it on the Record at submit time
// means resume commands don't have to re-derive it from the registry
// (which may not even be loaded yet for an arbitrary id).
type Record struct {
	ID          string         `json:"id"`
	Endpoint    string         `json:"endpoint"`                // task_post path, e.g. "serp/google/organic/task_post"
	TaskGetPath string         `json:"task_get_path,omitempty"` // task_get path, e.g. "serp/google/organic/task_get/advanced"
	SubmittedAt time.Time      `json:"submitted_at"`            // UTC
	Body        map[string]any `json:"body"`                    // the request body that was POSTed
}

// Store is a directory-backed task-record store. It is safe for concurrent
// use across goroutines — every mutation goes through writeAtomic, and we
// hold no in-memory state beyond the root path.
type Store struct {
	dir string
}

// NewStore returns a store rooted at dir, creating dir (mode 0700) if
// missing. Callers (cmd layer) are expected to resolve the directory via
// internal/config; this package does not consult $HOME.
func NewStore(dir string) (*Store, error) {
	if dir == "" {
		return nil, errs.NewUsage("tasks: store dir is required")
	}
	if err := os.MkdirAll(dir, dirPerm); err != nil {
		return nil, errs.NewFS(fmt.Sprintf("tasks: create store dir %q: %v", dir, err))
	}
	return &Store{dir: dir}, nil
}

// Dir returns the resolved root directory of the store.
func (s *Store) Dir() string { return s.dir }

// Path returns the on-disk path for the record with the given id. It is
// used by the Ctrl-C resume hint so the user can see exactly which file
// to inspect. Path does NOT validate the id — callers about to perform
// an FS operation must use the Put/Get/Delete entry points so that
// path-traversal IDs are rejected with a usage error.
func (s *Store) Path(id string) string {
	return filepath.Join(s.dir, id+".json")
}

// Put writes r atomically to <dir>/<id>.json. The write goes to a sibling
// tempfile and is then renamed into place; readers therefore never see a
// half-written file. Existing records are overwritten.
func (s *Store) Put(r Record) error {
	if err := validateID(r.ID); err != nil {
		return err
	}
	// Normalize timestamps to UTC so on-disk records are consistent
	// regardless of the caller's local zone.
	r.SubmittedAt = r.SubmittedAt.UTC()

	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return errs.NewFS(fmt.Sprintf("tasks: marshal record %q: %v", r.ID, err))
	}
	// Append a trailing newline so the file is well-formed for cat/less
	// and editors that complain about missing-newline-at-EOF.
	data = append(data, '\n')

	target := s.Path(r.ID)
	if err := writeAtomic(target, data); err != nil {
		return errs.NewFS(fmt.Sprintf("tasks: write record %q: %v", r.ID, err))
	}
	return nil
}

// Get loads the record with the given id. A missing record returns an
// errs.NewFS error; the caller decides the exit code.
func (s *Store) Get(id string) (Record, error) {
	if err := validateID(id); err != nil {
		return Record{}, err
	}
	path := s.Path(id)
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return Record{}, errs.NewFS(fmt.Sprintf("task %s not found", id))
		}
		return Record{}, errs.NewFS(fmt.Sprintf("tasks: read record %q: %v", id, err))
	}
	var r Record
	if err := json.Unmarshal(data, &r); err != nil {
		return Record{}, errs.NewFS(fmt.Sprintf("tasks: parse record %q: %v", id, err))
	}
	return r, nil
}

// List returns every record in the store, sorted by SubmittedAt descending
// (newest first). Files that don't end in ".json" are ignored, as are
// dotfiles (e.g. half-written ".<id>.json.tmp" that survived a crash).
// A corrupt JSON file is also skipped silently — better to surface the
// other records than to fail the whole listing on one bad file.
func (s *Store) List() ([]Record, error) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, errs.NewFS(fmt.Sprintf("tasks: list %q: %v", s.dir, err))
	}

	out := make([]Record, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		// Ignore dotfiles (incl. our own .*.tmp) and anything that
		// doesn't end in .json.
		if strings.HasPrefix(name, ".") {
			continue
		}
		if !strings.HasSuffix(name, ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(s.dir, name))
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				// Concurrent Delete; skip.
				continue
			}
			return nil, errs.NewFS(fmt.Sprintf("tasks: read %q: %v", name, err))
		}
		var r Record
		if err := json.Unmarshal(data, &r); err != nil {
			// Corrupt record — skip rather than poison the whole list.
			continue
		}
		out = append(out, r)
	}

	sort.Slice(out, func(i, j int) bool {
		return out[i].SubmittedAt.After(out[j].SubmittedAt)
	})
	return out, nil
}

// Delete removes the record with the given id. A missing record returns
// an errs.NewFS error so the caller can distinguish "deleted" from
// "wasn't there to begin with".
func (s *Store) Delete(id string) error {
	if err := validateID(id); err != nil {
		return err
	}
	path := s.Path(id)
	if err := os.Remove(path); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return errs.NewFS(fmt.Sprintf("task %s not found", id))
		}
		return errs.NewFS(fmt.Sprintf("tasks: remove %q: %v", id, err))
	}
	return nil
}

// validateID rejects empty IDs and any ID that would let the caller
// escape the store directory via path traversal. We're deliberately
// strict: the only IDs this package accepts are flat file basenames
// containing no path separators or ".." segments.
func validateID(id string) error {
	if id == "" {
		return errs.NewUsage("tasks: id is required")
	}
	if strings.ContainsAny(id, "/\\") {
		return errs.NewUsage(fmt.Sprintf("tasks: invalid id %q (contains path separator)", id))
	}
	if strings.Contains(id, "..") {
		return errs.NewUsage(fmt.Sprintf("tasks: invalid id %q (contains \"..\")", id))
	}
	// Defense-in-depth: filepath.Clean(id) on a flat basename should be
	// the id itself. If they differ, the id contained something funky.
	if filepath.Clean(id) != id {
		return errs.NewUsage(fmt.Sprintf("tasks: invalid id %q", id))
	}
	return nil
}

// writeAtomic writes data to path via a sibling tempfile + rename. The
// tempfile is named .<basename>.tmp so List can ignore it (dotfile
// prefix). On any error before the rename, the tempfile is removed.
func writeAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	base := filepath.Base(path)
	tmpPath := filepath.Join(dir, "."+base+".tmp")

	f, err := os.OpenFile(tmpPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, filePerm)
	if err != nil {
		return err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}
