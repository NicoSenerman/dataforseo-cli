package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/KLIXPERT-io/dataforseo-cli/internal/auth"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/batch"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/cache"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/cli"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/config"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/errs"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/httpclient"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/logs"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/registry"
	"github.com/spf13/cobra"
)

// batchEntry is the bulk-ranks-shaped registry entry used across the integration
// tests below. We keep it local rather than loading the real YAML so test
// authors can tweak BatchSize per case without editing files on disk.
func batchEntry(batchSize int) registry.Entry {
	return registry.Entry{
		Category:    "backlinks",
		Subcommand:  []string{"bulk-ranks", "live"},
		Path:        "backlinks/bulk_ranks/live",
		Method:      "POST",
		Mode:        "live",
		Description: "Backlinks bulk ranks live",
		Flags: []registry.Flag{
			{Name: "targets", Type: "stringSlice", Required: true, Batch: true, BatchSize: batchSize},
			{Name: "rank-scale", Type: "string", Default: "one_hundred", BodyKey: "rank_scale"},
		},
		Defaults: map[string]any{
			"rank_scale": "one_hundred",
		},
	}
}

// batchFixture wires a fake DataForSEO server, registry deps, and a batch-
// enabled leaf command. The handler counts calls and records each chunk's
// `targets` so tests can assert on chunking behavior end-to-end.
type batchFixture struct {
	srv          *httptest.Server
	leaf         *cobra.Command
	calls        atomic.Int64
	mu           atomic.Pointer[[][]string] // observed targets per call
	respFor      func(callIdx int, targets []string) (status int, body any)
	out          bytes.Buffer
	tmp          string
	resetGlobals func()
}

// newBatchFixture installs entry on a fresh root and points its HTTP at a
// httptest server whose response builder is provided by the test.
func newBatchFixture(t *testing.T, entry registry.Entry, respFor func(int, []string) (int, any)) *batchFixture {
	t.Helper()
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", tmp)
	t.Setenv(auth.EnvLogin, "testlogin")
	t.Setenv(auth.EnvPassword, "testpass")

	resetCLIGlobalsForTest()
	cli.Active.Format = "json"

	fx := &batchFixture{respFor: respFor, tmp: tmp}
	calls := &fx.calls
	fx.mu.Store(&[][]string{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		idx := int(calls.Add(1) - 1)
		// Decode the [{...}] body and extract the targets slice for the
		// per-call recording — the registry-level synthesizer always wraps
		// in a one-element batch.
		var arr []map[string]any
		if r.Body != nil {
			data, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(data, &arr)
		}
		var got []string
		if len(arr) > 0 {
			if t, ok := arr[0]["targets"].([]any); ok {
				for _, v := range t {
					if s, ok := v.(string); ok {
						got = append(got, s)
					}
				}
			}
		}
		// Append to the recorded calls slice. We re-snapshot the pointer to
		// avoid races with concurrent chunks.
		for {
			cur := fx.mu.Load()
			snap := append([][]string{}, (*cur)...)
			snap = append(snap, got)
			if fx.mu.CompareAndSwap(cur, &snap) {
				break
			}
		}
		status, body := respFor(idx, got)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(body)
	}))
	t.Cleanup(srv.Close)
	fx.srv = srv

	store, err := cache.New(cache.Options{Root: filepath.Join(tmp, "dfseo")})
	if err != nil {
		t.Fatalf("cache.New: %v", err)
	}
	factory := func(_ httpclient.Env, creds httpclient.Credentials, _ string, _ logs.Writer) (*httpclient.Client, error) {
		return httpclient.New(httpclient.Options{BaseURL: srv.URL, Creds: creds})
	}
	deps := registry.Deps{
		Cfg:       config.Default(),
		Store:     store,
		Globals:   cli.Active,
		NewClient: factory,
	}
	reg := &registry.Registry{Entries: []registry.Entry{entry}}
	root := &cobra.Command{Use: "dfseo"}
	if err := registry.Install(root, reg, deps); err != nil {
		t.Fatalf("Install: %v", err)
	}

	segs := append([]string{entry.Category}, entry.Subcommand...)
	leaf := findCobra(t, root, segs)
	leaf.SetContext(context.Background())
	leaf.SetOut(&fx.out)
	fx.leaf = leaf
	return fx
}

// observed returns a defensive copy of the recorded per-call targets.
func (fx *batchFixture) observed() [][]string {
	cur := fx.mu.Load()
	out := make([][]string, len(*cur))
	copy(out, *cur)
	return out
}

// envelopeFromTargets builds a DataForSEO-shaped success envelope echoing the
// targets back as result rows. Used by happy-path tests.
func envelopeFromTargets(targets []string) any {
	rows := make([]any, len(targets))
	for i, t := range targets {
		rows[i] = map[string]any{"target": t, "rank": 50 + i, "se_type": "backlinks"}
	}
	return map[string]any{
		"status_code":    20000,
		"status_message": "Ok.",
		"tasks": []any{map[string]any{
			"id":          "01010101-0000-0000-0000-000000000000",
			"status_code": 20000,
			"result":      []any{map[string]any{"items": rows}},
		}},
	}
}

// ---------------------------------------------------------------------------
// FR-028: --file routes the batch through file input. We write a 250-target
// .txt file and assert the leaf made 3 chunked calls (chunkSize=100) with
// the expected slices.
// ---------------------------------------------------------------------------

func TestBatchIntegration_FileChunking(t *testing.T) {
	entry := batchEntry(100)
	respFor := func(_ int, targets []string) (int, any) {
		return http.StatusOK, envelopeFromTargets(targets)
	}
	fx := newBatchFixture(t, entry, respFor)

	targets := make([]string, 250)
	for i := range targets {
		targets[i] = fmt.Sprintf("target-%d.example", i)
	}
	path := filepath.Join(fx.tmp, "targets.txt")
	if err := os.WriteFile(path, []byte(strings.Join(targets, "\n")+"\n"), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}

	// Set --file via cobra flag plumbing. Required-batch flag (`targets`) must
	// be satisfiable through --file alone.
	if err := fx.leaf.Flags().Set("file", path); err != nil {
		t.Fatalf("set --file: %v", err)
	}

	if err := fx.leaf.RunE(fx.leaf, nil); err != nil {
		t.Fatalf("RunE: %v", err)
	}

	if got := fx.calls.Load(); got != 3 {
		t.Fatalf("expected 3 chunked POSTs, got %d", got)
	}
	// Concurrency reorders network arrivals, so we assert on the multiset of
	// observed chunk sizes rather than the per-call order.
	calls := fx.observed()
	sizes := []int{len(calls[0]), len(calls[1]), len(calls[2])}
	count100, count50 := 0, 0
	for _, s := range sizes {
		switch s {
		case 100:
			count100++
		case 50:
			count50++
		}
	}
	if count100 != 2 || count50 != 1 {
		t.Errorf("chunk sizes %v: want two of 100 and one of 50", sizes)
	}
	// Output is a merged JSON list with 3 result rows (one per chunk's items).
	// Items are nested per-chunk so we just check the merged length is sensible.
	if !json.Valid(fx.out.Bytes()) {
		t.Fatalf("output not valid JSON:\n%s", fx.out.String())
	}
}

// ---------------------------------------------------------------------------
// FR-029: stdin piping. Auto-pick when stdin is non-TTY and --file is absent
// and the scalar flag isn't set.
// ---------------------------------------------------------------------------

func TestBatchIntegration_StdinPiping(t *testing.T) {
	entry := batchEntry(100)
	respFor := func(_ int, targets []string) (int, any) {
		return http.StatusOK, envelopeFromTargets(targets)
	}
	fx := newBatchFixture(t, entry, respFor)

	// Pipe 3 targets via stdin.
	stdin := strings.NewReader("a.example\nb.example\nc.example\n")
	restore := registry.SetStdinForTest(stdin, false)
	t.Cleanup(restore)

	if err := fx.leaf.RunE(fx.leaf, nil); err != nil {
		t.Fatalf("RunE: %v", err)
	}
	if got := fx.calls.Load(); got != 1 {
		t.Errorf("expected 1 call (3 items, no chunking needed), got %d", got)
	}
	calls := fx.observed()
	if len(calls[0]) != 3 || calls[0][0] != "a.example" {
		t.Errorf("unexpected chunk %v", calls[0])
	}
}

// ---------------------------------------------------------------------------
// FR-030: partial failure. 4 chunks, chunk #2 (idx=1) returns 40400. The
// command exits 5 with PartialFailure details, the 3 successful chunks are
// still merged onto stdout.
// ---------------------------------------------------------------------------

func TestBatchIntegration_PartialFailure(t *testing.T) {
	entry := batchEntry(2) // small chunk size keeps the test compact
	respFor := func(idx int, targets []string) (int, any) {
		if idx == 1 {
			return http.StatusNotFound, map[string]any{
				"status_code":    40400,
				"status_message": "Not Found",
			}
		}
		return http.StatusOK, envelopeFromTargets(targets)
	}
	fx := newBatchFixture(t, entry, respFor)

	if err := fx.leaf.Flags().Set("targets", "a,b,c,d,e,f,g,h"); err != nil {
		t.Fatalf("set targets: %v", err)
	}

	err := fx.leaf.RunE(fx.leaf, nil)
	if err == nil {
		t.Fatal("expected partial-batch error")
	}
	e, ok := errs.AsDfseoError(err)
	if !ok {
		t.Fatalf("error not *errs.Error: %v", err)
	}
	if got := errs.ExitCode(err); got != 5 {
		t.Errorf("exit code = %d, want 5", got)
	}
	if e.Kind != errs.KindPartialBatch {
		t.Errorf("Kind = %v, want KindPartialBatch", e.Kind)
	}
	pf, ok := e.Details.(batch.PartialFailure)
	if !ok {
		t.Fatalf("Details not PartialFailure: %T", e.Details)
	}
	if !pf.Partial {
		t.Error("Details.Partial should be true (FR-030 marker)")
	}
	if pf.Total != 4 || pf.Failed != 1 || pf.Succeeded != 3 {
		t.Errorf("counters: total=%d ok=%d fail=%d (want 4/3/1)", pf.Total, pf.Succeeded, pf.Failed)
	}
	// Successful chunks were merged to stdout despite the failure.
	if !json.Valid(fx.out.Bytes()) {
		t.Errorf("output not valid JSON despite partial success:\n%s", fx.out.String())
	}
}

// ---------------------------------------------------------------------------
// FR-031: --dry-run prints a preview envelope and makes zero API calls.
// ---------------------------------------------------------------------------

func TestBatchIntegration_DryRun(t *testing.T) {
	entry := batchEntry(100)
	respFor := func(_ int, _ []string) (int, any) {
		t.Fatal("respFor must not be called under --dry-run")
		return 0, nil
	}
	fx := newBatchFixture(t, entry, respFor)

	if err := fx.leaf.Flags().Set("targets", strings.Repeat("a.example,", 249)+"a.example"); err != nil {
		t.Fatalf("set targets: %v", err)
	}
	if err := fx.leaf.Flags().Set("dry-run", "true"); err != nil {
		t.Fatalf("set dry-run: %v", err)
	}

	if err := fx.leaf.RunE(fx.leaf, nil); err != nil {
		t.Fatalf("RunE: %v", err)
	}
	if got := fx.calls.Load(); got != 0 {
		t.Errorf("dry-run made %d API calls, want 0", got)
	}
	var preview map[string]any
	if err := json.Unmarshal(fx.out.Bytes(), &preview); err != nil {
		t.Fatalf("preview not JSON: %v\n%s", err, fx.out.String())
	}
	if preview["dry_run"] != true {
		t.Errorf("preview missing dry_run flag: %+v", preview)
	}
	if got := preview["items"].(float64); got != 250 {
		t.Errorf("items = %v, want 250", got)
	}
	if got := preview["api_calls"].(float64); got != 3 {
		t.Errorf("api_calls = %v, want 3", got)
	}
}

// ---------------------------------------------------------------------------
// FR-029 (negative): when stdin is a TTY and no items are supplied via
// --file or scalar flag, the command fails with a usage error rather than
// hanging on stdin or silently calling the API with an empty list.
// ---------------------------------------------------------------------------

func TestBatchIntegration_NoItemsIsUsageError(t *testing.T) {
	entry := batchEntry(100)
	fx := newBatchFixture(t, entry, func(int, []string) (int, any) {
		t.Fatal("API must not be hit when no items supplied")
		return 0, nil
	})

	// Force the "stdin is a TTY" branch so resolveBatchItems falls into "none".
	restore := registry.SetStdinForTest(strings.NewReader(""), true)
	t.Cleanup(restore)

	err := fx.leaf.RunE(fx.leaf, nil)
	if err == nil {
		t.Fatal("expected usage error when no items source resolves")
	}
	if got := errs.ExitCode(err); got != 1 {
		t.Errorf("exit code = %d, want 1 (usage)", got)
	}
}

// ---------------------------------------------------------------------------
// Help-text presence: the FR-032 contract is unchanged AND --file /
// --concurrency / --dry-run are bound on the leaf.
// ---------------------------------------------------------------------------

func TestBatchIntegration_HelpFlagsPresent(t *testing.T) {
	entry := batchEntry(100)
	fx := newBatchFixture(t, entry, func(int, []string) (int, any) { return 200, nil })

	for _, name := range []string{"file", "concurrency", "dry-run", "targets", "rank-scale"} {
		if fx.leaf.Flags().Lookup(name) == nil {
			t.Errorf("expected leaf to bind --%s", name)
		}
	}
	// Concurrency default (FR-030).
	if got, _ := fx.leaf.Flags().GetInt("concurrency"); got != batch.DefaultConcurrency {
		t.Errorf("concurrency default = %d, want %d", got, batch.DefaultConcurrency)
	}
}
