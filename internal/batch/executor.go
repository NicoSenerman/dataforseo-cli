package batch

import (
	"context"
	"sort"
	"sync"

	"github.com/KLIXPERT-io/dataforseo-cli/internal/errs"
)

// DefaultConcurrency is the FR-030 baseline: 4 in-flight chunks. The
// synthesizer surfaces this as the default for --concurrency on every
// batch-enabled command.
const DefaultConcurrency = 4

// ChunkFn runs one chunk and returns the raw response bytes (typically a
// DataForSEO envelope JSON). Errors should be *errs.Error so the executor can
// preserve the structured shape in the partial-failure summary.
//
// Implementations must respect ctx; the executor cancels ctx as soon as it
// decides to stop (e.g. on caller cancellation).
type ChunkFn func(ctx context.Context, idx int, chunk []string) ([]byte, error)

// ChunkResult is one entry in the per-chunk result list. Exactly one of Body
// or Err is non-nil/non-empty.
type ChunkResult struct {
	Index int    // 0-based chunk index; preserved order in Run's output
	Items int    // number of items in this chunk (for the partial-failure summary)
	Body  []byte // raw response bytes on success
	Err   error  // *errs.Error on failure
}

// FailureDetail is the structured-error sub-shape we emit under
// errs.Error.Details when at least one chunk fails. The synthesizer wraps
// these via errs.NewPartialBatch and the pipeline formatter prints them as
// part of the FR-044 envelope.
type FailureDetail struct {
	Index         int    `json:"chunk"`
	Items         int    `json:"items"`
	StatusCode    int    `json:"status_code,omitempty"`
	StatusMessage string `json:"status_message"`
}

// PartialFailure is the Details payload attached to a KindPartialBatch error.
// `partial: true` is the FR-030 marker callers/agents look for.
type PartialFailure struct {
	Partial   bool            `json:"partial"`
	Total     int             `json:"total_chunks"`
	Succeeded int             `json:"succeeded"`
	Failed    int             `json:"failed"`
	Failures  []FailureDetail `json:"failures"`
}

// Run executes chunks via fn with at most `concurrency` in-flight. It always
// returns the per-chunk results in input order; the second return value is
// non-nil iff at least one chunk failed AND at least one succeeded (partial
// failure → exit 5 / FR-030). When every chunk fails, Run returns the first
// error verbatim so the caller can map it through errs.ExitCode normally
// (e.g. a 401 across the board surfaces as auth, not partial-batch). When
// every chunk succeeds, the error is nil.
//
// concurrency <= 0 uses DefaultConcurrency. An empty chunks slice returns
// (nil, nil).
func Run(ctx context.Context, chunks [][]string, concurrency int, fn ChunkFn) ([]ChunkResult, error) {
	if len(chunks) == 0 {
		return nil, nil
	}
	if concurrency <= 0 {
		concurrency = DefaultConcurrency
	}
	if concurrency > len(chunks) {
		concurrency = len(chunks)
	}

	results := make([]ChunkResult, len(chunks))
	for i, c := range chunks {
		results[i] = ChunkResult{Index: i, Items: len(c)}
	}

	// Bounded concurrency via a buffered semaphore. We deliberately don't use
	// errgroup.WithContext because we want partial failure: one chunk's error
	// must NOT cancel siblings — callers expect every chunk to be attempted.
	// On caller-side ctx cancellation we still propagate via the per-chunk
	// ctx check inside fn.
	sem := make(chan struct{}, concurrency)
	var wg sync.WaitGroup

	for i, c := range chunks {
		i, c := i, c
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				results[i].Err = errs.NewNetwork("batch cancelled before chunk dispatch: " + ctx.Err().Error())
				return
			}
			defer func() { <-sem }()
			body, err := fn(ctx, i, c)
			results[i].Body = body
			results[i].Err = err
		}()
	}
	wg.Wait()

	// Classify outcome.
	var firstErr error
	failed := 0
	succeeded := 0
	for _, r := range results {
		if r.Err != nil {
			failed++
			if firstErr == nil {
				firstErr = r.Err
			}
		} else {
			succeeded++
		}
	}
	if failed == 0 {
		return results, nil
	}
	if succeeded == 0 {
		// Total failure: surface the first error verbatim. The caller's exit
		// code logic decides how to map it (auth/network/api/...).
		return results, firstErr
	}
	// Partial failure: build a structured summary. Stable order makes test
	// output predictable and the JSON payload easier to diff.
	failures := make([]FailureDetail, 0, failed)
	for _, r := range results {
		if r.Err == nil {
			continue
		}
		fd := FailureDetail{Index: r.Index, Items: r.Items}
		if e, ok := errs.AsDfseoError(r.Err); ok {
			fd.StatusCode = e.StatusCode
			fd.StatusMessage = e.StatusMessage
		} else {
			fd.StatusMessage = r.Err.Error()
		}
		failures = append(failures, fd)
	}
	sort.Slice(failures, func(i, j int) bool { return failures[i].Index < failures[j].Index })
	pf := PartialFailure{
		Partial:   true,
		Total:     len(results),
		Succeeded: succeeded,
		Failed:    failed,
		Failures:  failures,
	}
	return results, errs.NewPartialBatch(
		"partial batch failure: see details.failures",
		pf,
	)
}
