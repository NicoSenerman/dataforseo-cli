package registry

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/KLIXPERT-io/dataforseo-cli/internal/auth"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/batch"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/cache"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/errs"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/httpclient"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

// Batch-control flag names. Reserved on every batch-enabled leaf so the user-
// space flag space is predictable; if a registry author later names a flag
// "file" or "concurrency" the loader rejects it (see findBatchFlag).
const (
	batchFileFlag        = "file"
	batchConcurrencyFlag = "concurrency"
	batchDryRunFlag      = "dry-run"
)

// findBatchFlag returns the (one-and-only, validated by the loader) batch
// flag declared on entry, or nil if the entry isn't batch-enabled.
func findBatchFlag(entry Entry) *Flag {
	for i := range entry.Flags {
		if entry.Flags[i].Batch {
			return &entry.Flags[i]
		}
	}
	return nil
}

// bindBatchFlags adds --file, --concurrency, --dry-run to a leaf command
// whose entry declares a batch flag. Idempotent only at install time — the
// synthesizer calls this exactly once per leaf.
func bindBatchFlags(cmd *cobra.Command) {
	cmd.Flags().String(batchFileFlag, "",
		"read items from path (.txt|.csv|.json; ext detection, content sniff fallback) (FR-028)")
	cmd.Flags().Int(batchConcurrencyFlag, batch.DefaultConcurrency,
		"max in-flight chunks when item count > batch_size (FR-030)")
	cmd.Flags().Bool(batchDryRunFlag, false,
		"print total items + chunk count and exit without calling the API (FR-031)")
}

// stdinReader is overridden in tests so they can simulate a piped stdin
// without re-redirecting os.Stdin (which leaks across tests).
var stdinReader io.Reader = os.Stdin

// stdinIsTTY reports whether stdin is attached to a terminal. When false we
// auto-pick stdin as the batch source (FR-029) provided --file isn't passed
// and no items are supplied via the scalar flag. Tests can flip this via
// SetStdinIsTTYForTest.
var stdinIsTTYFn = defaultStdinIsTTY

func defaultStdinIsTTY() bool {
	f, ok := stdinReader.(*os.File)
	if !ok {
		return true // anything that isn't a real *os.File is a buffer/pipe in tests
	}
	return term.IsTerminal(int(f.Fd()))
}

// SetStdinForTest replaces the package-level stdin source and TTY check.
// Tests use it to inject a *bytes.Reader and pretend the pipe is real.
func SetStdinForTest(r io.Reader, isTTY bool) func() {
	prevReader := stdinReader
	prevTTY := stdinIsTTYFn
	stdinReader = r
	stdinIsTTYFn = func() bool { return isTTY }
	return func() {
		stdinReader = prevReader
		stdinIsTTYFn = prevTTY
	}
}

// resolveBatchItems decides where to read items from on a batch-enabled leaf.
// Precedence (FR-028 / FR-029):
//
//  1. --file <path> if non-empty.
//  2. The scalar flag on the command (cmd.Flags().Changed(name)) if set.
//  3. stdin if stdin is not a TTY and neither (1) nor (2) applied.
//
// Returns ([], "scalar"|"file"|"stdin"|"none", nil). The source string is
// surfaced in error messages so the user knows where the empty list came from.
func resolveBatchItems(cmd *cobra.Command, batchFlag *Flag) ([]string, string, error) {
	filePath, _ := cmd.Flags().GetString(batchFileFlag)
	if filePath != "" {
		items, err := batch.ReadFile(filePath)
		return items, "file", err
	}
	if cmd.Flags().Changed(batchFlag.Name) {
		v, err := cmd.Flags().GetStringSlice(batchFlag.Name)
		if err != nil {
			return nil, "scalar", errs.NewUsage(fmt.Sprintf(
				"flag --%s: %v", batchFlag.Name, err))
		}
		return v, "scalar", nil
	}
	if !stdinIsTTYFn() {
		items, err := batch.ReadAll(stdinReader)
		return items, "stdin", err
	}
	return nil, "none", nil
}

// runBatchMode is the FR-028..FR-031 executor. It is invoked from makeRunE
// when entry.batchFlag != nil AND the user actually supplied items via one
// of the three input modes. When no items are supplied (--file empty AND
// scalar flag not set AND stdin is a TTY), the caller falls back to the
// normal live-mode RunE so single-call workflows still work.
//
// Cache is hit per chunk: each chunk has its own request body and therefore
// its own cache key. The merged composite is NOT cached — we keep cache
// granularity at the unit the API would charge for, which is the chunk.
func runBatchMode(cmd *cobra.Command, entry Entry, deps Deps, batchFlag *Flag, items []string, source string) error {
	// --dry-run: print the preview and exit 0 without touching the network.
	dryRun, _ := cmd.Flags().GetBool(batchDryRunFlag)
	chunkSize := batchFlag.BatchSize
	if chunkSize <= 0 {
		chunkSize = batch.DefaultChunkSize
	}
	chunkCount := batch.CountChunks(len(items), chunkSize)
	if dryRun {
		return writeDryRun(cmd, entry, source, len(items), chunkSize, chunkCount)
	}

	if len(items) == 0 {
		return errs.NewUsage(fmt.Sprintf(
			"--%s, --%s, or piped stdin is required for this command (got 0 items from %s)",
			batchFlag.Name, batchFileFlag, source))
	}

	// Resolve env + creds once for the whole batch — every chunk uses the
	// same auth and base URL.
	env, err := httpclient.ResolveEnv(deps.Cfg, deps.Globals.Sandbox, deps.Globals.Live)
	if err != nil {
		return err
	}
	creds, src, err := auth.Load(deps.Cfg)
	if err != nil {
		return err
	}
	if src == auth.SourceNone {
		return errs.NewAuth(0, "no credentials — run 'dfseo init'")
	}

	// Compose the per-chunk body skeleton: every flag value EXCEPT the batch
	// items. We rebuild the items slot per chunk below.
	skeleton, _, ferr := composeRequest(cmd, entry)
	if ferr != nil {
		return ferr
	}
	bodyKey := batchFlag.BodyKey
	if bodyKey == "" {
		bodyKey = batchFlag.Name
	}
	delete(skeleton, bodyKey)
	delete(skeleton, batchFlag.Name) // safety: covers the no-body_key case too

	concurrency, _ := cmd.Flags().GetInt(batchConcurrencyFlag)
	chunks := batch.Chunk(items, chunkSize)
	store := deps.store()
	cacheEnv := mapCacheEnv(env)

	client, err := deps.NewClient(env, creds, commandPath(cmd), deps.logger())
	if err != nil {
		return err
	}

	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}

	results, runErr := batch.Run(ctx, chunks, concurrency, func(c context.Context, _ int, chunk []string) ([]byte, error) {
		body := make(map[string]any, len(skeleton)+1)
		for k, v := range skeleton {
			body[k] = v
		}
		body[bodyKey] = chunk

		// Per-chunk cache key. Chunks differ by `chunk` so the cache key
		// derivation already changes per call without any extra mixing.
		key, kerr := cache.DeriveKey(cacheEnv, entry.Method, entry.Path, body)
		if kerr != nil {
			return nil, kerr
		}
		if !deps.Globals.NoCache && store != nil {
			if hit, ok, _ := store.Lookup(key, cacheEnv); ok {
				return hit.Body, nil
			}
		}
		raw, _, perr := client.Post(c, entry.Path, []any{body})
		if perr != nil {
			return nil, perr
		}
		if !deps.Globals.NoCache && store != nil {
			ttl := resolveTTL(deps.Globals.CacheTTL, entry.TTLOverride, deps.Cfg)
			if ttl > 0 {
				_ = store.Put(key, cacheEnv, entry.Category, entry.Method, entry.Path, raw, ttl, body)
			}
		}
		return raw, nil
	})

	// Collect successful bodies in input order.
	successBodies := make([][]byte, 0, len(results))
	for _, r := range results {
		if r.Err == nil && len(r.Body) > 0 {
			successBodies = append(successBodies, r.Body)
		}
	}

	// All-failure case: runErr is the first error verbatim. Surface it; no
	// merged output to write.
	if runErr != nil && len(successBodies) == 0 {
		return runErr
	}

	// Partial-failure case: merge the successes, write them on stdout (FR-030
	// "partial results on stdout"), THEN return the structured partial error
	// so main.go also emits the FR-044 envelope and exits 5.
	merged, mergeErr := batch.Merge(successBodies)
	if mergeErr != nil {
		return mergeErr
	}
	if _, pwErr := runPipelineAndWrite(cmd, merged, entry, deps.Globals); pwErr != nil {
		// If formatting itself failed, return that error rather than the
		// partial — formatting is the higher-priority error to surface.
		return pwErr
	}
	return runErr // nil on full success, *PartialBatch on partial
}

// writeDryRun prints a small JSON envelope describing what runBatchMode would
// do. JSON keeps the output script-friendly — agents can parse counts back
// out without grepping. We bypass the format pipeline because the contents
// are CLI metadata, not an API payload.
func writeDryRun(cmd *cobra.Command, entry Entry, source string, items, chunkSize, chunkCount int) error {
	preview := map[string]any{
		"dry_run":     true,
		"endpoint":    entry.Path,
		"source":      source,
		"items":       items,
		"batch_size":  chunkSize,
		"api_calls":   chunkCount,
		"concurrency": readInt(cmd, batchConcurrencyFlag),
	}
	out, err := json.MarshalIndent(preview, "", "  ")
	if err != nil {
		return errs.NewFS(fmt.Sprintf("dry-run: marshal preview: %v", err))
	}
	if _, werr := cmd.OutOrStdout().Write(out); werr != nil {
		return errs.NewFS(fmt.Sprintf("dry-run: write stdout: %v", werr))
	}
	if !strings.HasSuffix(string(out), "\n") {
		_, _ = cmd.OutOrStdout().Write([]byte("\n"))
	}
	return nil
}

// readInt is a tiny helper so the dry-run preview reads concurrency without
// noisy error handling — the flag is bound by bindBatchFlags so GetInt cannot
// realistically fail here.
func readInt(cmd *cobra.Command, name string) int {
	v, _ := cmd.Flags().GetInt(name)
	return v
}
