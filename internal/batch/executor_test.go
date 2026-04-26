package batch

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KLIXPERT-io/dataforseo-cli/internal/errs"
)

// TestRun_AllSuccess: every chunk succeeds, results come back in input order,
// and Run returns nil error.
func TestRun_AllSuccess(t *testing.T) {
	chunks := [][]string{{"a"}, {"b"}, {"c"}}
	ctx := context.Background()
	results, err := Run(ctx, chunks, 2, func(_ context.Context, idx int, c []string) ([]byte, error) {
		return []byte(fmt.Sprintf(`{"i":%d,"item":%q}`, idx, c[0])), nil
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(results) != 3 {
		t.Fatalf("got %d results, want 3", len(results))
	}
	for i, r := range results {
		if r.Index != i {
			t.Errorf("result[%d].Index = %d, want %d", i, r.Index, i)
		}
		if r.Err != nil {
			t.Errorf("result[%d].Err = %v", i, r.Err)
		}
	}
}

// TestRun_PartialFailure: half succeed, half fail, Run returns an
// errs.NewPartialBatch with details. Successes must still be present in
// results so the caller can merge them.
func TestRun_PartialFailure(t *testing.T) {
	chunks := [][]string{{"ok1"}, {"fail1"}, {"ok2"}, {"fail2"}}
	results, err := Run(context.Background(), chunks, 4, func(_ context.Context, idx int, c []string) ([]byte, error) {
		if c[0][:2] == "fa" {
			return nil, errs.NewAPI(40400, "not found", "test/path")
		}
		return []byte(fmt.Sprintf(`{"chunk":%d}`, idx)), nil
	})
	if err == nil {
		t.Fatal("expected partial-batch error")
	}
	e, ok := errs.AsDfseoError(err)
	if !ok {
		t.Fatalf("error is not *errs.Error: %v", err)
	}
	if e.Kind != errs.KindPartialBatch {
		t.Errorf("Kind = %v, want KindPartialBatch", e.Kind)
	}
	pf, ok := e.Details.(PartialFailure)
	if !ok {
		t.Fatalf("Details not PartialFailure: %T", e.Details)
	}
	if !pf.Partial {
		t.Error("Details.Partial should be true")
	}
	if pf.Total != 4 || pf.Succeeded != 2 || pf.Failed != 2 {
		t.Errorf("counters: total=%d ok=%d fail=%d (want 4/2/2)", pf.Total, pf.Succeeded, pf.Failed)
	}
	if len(pf.Failures) != 2 {
		t.Fatalf("Failures len = %d, want 2", len(pf.Failures))
	}
	// Failures must be sorted by chunk index.
	if pf.Failures[0].Index != 1 || pf.Failures[1].Index != 3 {
		t.Errorf("Failures unordered: %+v", pf.Failures)
	}
	// Result slice still carries successes for the caller's merge step.
	successCount := 0
	for _, r := range results {
		if r.Err == nil {
			successCount++
		}
	}
	if successCount != 2 {
		t.Errorf("results survives count = %d, want 2", successCount)
	}
}

// TestRun_AllFailure: every chunk errors → Run returns the FIRST error
// verbatim (not wrapped in PartialBatch) so e.g. an across-the-board 401
// surfaces as auth, exit 2, not partial-batch exit 5.
func TestRun_AllFailure(t *testing.T) {
	chunks := [][]string{{"a"}, {"b"}}
	results, err := Run(context.Background(), chunks, 2, func(_ context.Context, _ int, _ []string) ([]byte, error) {
		return nil, errs.NewAuth(40101, "credentials rejected")
	})
	if err == nil {
		t.Fatal("expected error")
	}
	e, ok := errs.AsDfseoError(err)
	if !ok || e.Kind != errs.KindAuth {
		t.Errorf("expected KindAuth verbatim, got %v", err)
	}
	for _, r := range results {
		if r.Err == nil {
			t.Errorf("expected every result to carry an err, got %+v", r)
		}
	}
}

// TestRun_ConcurrencyBound: with concurrency=2 and 5 chunks, never more than
// 2 may be running simultaneously. We track the live count via atomic.
func TestRun_ConcurrencyBound(t *testing.T) {
	chunks := make([][]string, 5)
	for i := range chunks {
		chunks[i] = []string{"x"}
	}

	var inflight, peak atomic.Int32
	_, err := Run(context.Background(), chunks, 2, func(_ context.Context, _ int, _ []string) ([]byte, error) {
		n := inflight.Add(1)
		// crude peak tracker; CAS not required because we only need a
		// monotonic upper bound, not a precise high-water mark
		for {
			old := peak.Load()
			if n <= old {
				break
			}
			if peak.CompareAndSwap(old, n) {
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
		inflight.Add(-1)
		return []byte("ok"), nil
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := peak.Load(); got > 2 {
		t.Errorf("peak in-flight = %d, want <= 2", got)
	}
}

// TestRun_Cancellation: ctx canceled mid-batch → unstarted chunks pick up the
// cancellation as their error. The number of API calls actually made may
// vary; what matters is no chunk panics and Run still returns results in
// input order.
func TestRun_Cancellation(t *testing.T) {
	chunks := make([][]string, 50)
	for i := range chunks {
		chunks[i] = []string{"x"}
	}

	ctx, cancel := context.WithCancel(context.Background())
	// Cancel almost immediately so most chunks see ctx.Done() before they
	// can start.
	go func() {
		time.Sleep(2 * time.Millisecond)
		cancel()
	}()

	results, _ := Run(ctx, chunks, 2, func(c context.Context, _ int, _ []string) ([]byte, error) {
		select {
		case <-c.Done():
			return nil, errs.NewNetwork("cancelled in-flight: " + c.Err().Error())
		case <-time.After(50 * time.Millisecond):
			return []byte("ok"), nil
		}
	})
	if len(results) != 50 {
		t.Errorf("expected 50 result slots regardless of cancellation, got %d", len(results))
	}
}

// TestRun_EmptyChunks: zero chunks → nil + nil. The synthesizer guards
// against this earlier (empty items → usage error) but Run should still be
// a no-op when called with nothing.
func TestRun_EmptyChunks(t *testing.T) {
	results, err := Run(context.Background(), nil, 4, func(_ context.Context, _ int, _ []string) ([]byte, error) {
		t.Fatal("fn should not be invoked for empty chunks")
		return nil, nil
	})
	if err != nil {
		t.Errorf("err = %v, want nil", err)
	}
	if len(results) != 0 {
		t.Errorf("results len = %d, want 0", len(results))
	}
}

// TestRun_NonStructuredError: a chunk fn that returns a plain error.New gets
// its message captured in the FailureDetail without panicking. The structured
// wrapper still exits 5 because the partial-batch shape is what surfaced.
func TestRun_NonStructuredError(t *testing.T) {
	chunks := [][]string{{"a"}, {"b"}, {"c"}}
	_, err := Run(context.Background(), chunks, 2, func(_ context.Context, idx int, _ []string) ([]byte, error) {
		if idx == 1 {
			return nil, errors.New("plain error")
		}
		return []byte("ok"), nil
	})
	if err == nil {
		t.Fatal("expected partial-batch error")
	}
	e, ok := errs.AsDfseoError(err)
	if !ok || e.Kind != errs.KindPartialBatch {
		t.Errorf("kind = %v, want partial-batch", err)
	}
	pf := e.Details.(PartialFailure)
	if pf.Failures[0].StatusMessage != "plain error" {
		t.Errorf("plain-error message lost: %+v", pf.Failures[0])
	}
}
