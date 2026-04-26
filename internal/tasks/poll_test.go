package tasks

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

// fakePollable feeds a canned (ready, payload, err) tuple per call. If calls
// exceed len(results), it panics — the test should bound how many Fetches it
// expects.
type fakePollable struct {
	mu      sync.Mutex
	calls   int
	results []fetchResult
}

type fetchResult struct {
	ready   bool
	payload []byte
	err     error
}

func (f *fakePollable) Fetch(ctx context.Context) (bool, []byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.calls >= len(f.results) {
		panic("fakePollable: Fetch called more times than canned results")
	}
	r := f.results[f.calls]
	f.calls++
	return r.ready, r.payload, r.err
}

// recordingSleep captures sleep durations without actually sleeping. It still
// honours ctx so cancellation tests work.
type recordingSleep struct {
	mu    sync.Mutex
	calls []time.Duration
}

func (r *recordingSleep) sleep(ctx context.Context, d time.Duration) error {
	r.mu.Lock()
	r.calls = append(r.calls, d)
	r.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	return nil
}

func (r *recordingSleep) snapshot() []time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]time.Duration, len(r.calls))
	copy(out, r.calls)
	return out
}

// TestDefaultSchedule pins the FR-027 backoff so future edits trip the test.
func TestDefaultSchedule(t *testing.T) {
	want := []time.Duration{
		2 * time.Second,
		4 * time.Second,
		8 * time.Second,
		16 * time.Second,
		30 * time.Second,
	}
	if len(DefaultSchedule) != len(want) {
		t.Fatalf("DefaultSchedule len = %d, want %d", len(DefaultSchedule), len(want))
	}
	for i, d := range want {
		if DefaultSchedule[i] != d {
			t.Errorf("DefaultSchedule[%d] = %v, want %v", i, DefaultSchedule[i], d)
		}
	}
}

func TestPoll_ReadyFirstCall_NoSleep(t *testing.T) {
	rs := &recordingSleep{}
	fp := &fakePollable{results: []fetchResult{
		{ready: true, payload: []byte("ok")},
	}}

	got, err := Poll(context.Background(), fp, &PollOptions{Sleep: rs.sleep})
	if err != nil {
		t.Fatalf("Poll: %v", err)
	}
	if string(got) != "ok" {
		t.Errorf("payload = %q, want %q", got, "ok")
	}
	if calls := rs.snapshot(); len(calls) != 0 {
		t.Errorf("sleep calls = %v, want none", calls)
	}
	if fp.calls != 1 {
		t.Errorf("fetch calls = %d, want 1", fp.calls)
	}
}

func TestPoll_ReadyAfterN_SleepsBetween(t *testing.T) {
	rs := &recordingSleep{}
	fp := &fakePollable{results: []fetchResult{
		{ready: false},
		{ready: false},
		{ready: false},
		{ready: true, payload: []byte("done")},
	}}

	got, err := Poll(context.Background(), fp, &PollOptions{Sleep: rs.sleep})
	if err != nil {
		t.Fatalf("Poll: %v", err)
	}
	if string(got) != "done" {
		t.Errorf("payload = %q, want %q", got, "done")
	}

	// 4 fetches → 3 sleeps, indexed 0..2 of DefaultSchedule.
	want := []time.Duration{2 * time.Second, 4 * time.Second, 8 * time.Second}
	got2 := rs.snapshot()
	if len(got2) != len(want) {
		t.Fatalf("sleep calls = %v, want %v", got2, want)
	}
	for i, d := range want {
		if got2[i] != d {
			t.Errorf("sleep[%d] = %v, want %v", i, got2[i], d)
		}
	}
}

func TestPoll_BeyondScheduleCapsAt30s(t *testing.T) {
	rs := &recordingSleep{}
	// 8 fetches: first 7 not ready, last ready → 7 sleeps.
	results := make([]fetchResult, 0, 8)
	for i := 0; i < 7; i++ {
		results = append(results, fetchResult{ready: false})
	}
	results = append(results, fetchResult{ready: true, payload: []byte("k")})
	fp := &fakePollable{results: results}

	if _, err := Poll(context.Background(), fp, &PollOptions{Sleep: rs.sleep}); err != nil {
		t.Fatalf("Poll: %v", err)
	}

	want := []time.Duration{
		2 * time.Second,
		4 * time.Second,
		8 * time.Second,
		16 * time.Second,
		30 * time.Second,
		30 * time.Second, // capped
		30 * time.Second, // capped
	}
	got := rs.snapshot()
	if len(got) != len(want) {
		t.Fatalf("sleep calls = %v, want %v", got, want)
	}
	for i, d := range want {
		if got[i] != d {
			t.Errorf("sleep[%d] = %v, want %v", i, got[i], d)
		}
	}
}

func TestPoll_FetchErrorPropagates(t *testing.T) {
	rs := &recordingSleep{}
	boom := errors.New("boom")
	fp := &fakePollable{results: []fetchResult{
		{ready: false},
		{err: boom},
	}}

	_, err := Poll(context.Background(), fp, &PollOptions{Sleep: rs.sleep})
	if !errors.Is(err, boom) {
		t.Fatalf("Poll err = %v, want %v", err, boom)
	}
	if fp.calls != 2 {
		t.Errorf("fetch calls = %d, want 2", fp.calls)
	}
	// One sleep between the two fetches.
	if calls := rs.snapshot(); len(calls) != 1 {
		t.Errorf("sleep calls = %v, want 1 entry", calls)
	}
}

// TestPoll_CtxCancelledMidSleep wires a fake Sleep that respects ctx, then
// has a goroutine cancel mid-sleep; Poll must return context.Canceled.
func TestPoll_CtxCancelledMidSleep(t *testing.T) {
	// The fake Sleep here actually blocks until ctx cancels (or a long
	// timeout that should never fire in the test). This exercises the
	// "ctx.Done() wins the select" path.
	blockingSleep := func(ctx context.Context, d time.Duration) error {
		t := time.NewTimer(2 * time.Second) // safety net
		defer t.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
			return nil
		}
	}

	fp := &fakePollable{results: []fetchResult{
		{ready: false},
		// If Poll incorrectly proceeds past the cancelled sleep, this
		// second result would be consumed and the test would still
		// notice via the err check below.
		{ready: true, payload: []byte("should-not-reach")},
	}}

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		// Give Poll time to enter the sleep before cancelling.
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()

	_, err := Poll(ctx, fp, &PollOptions{Sleep: blockingSleep})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Poll err = %v, want context.Canceled", err)
	}
}

// TestPoll_CtxAlreadyCancelled — if ctx is already done, Poll should bail
// before issuing even the first Fetch.
func TestPoll_CtxAlreadyCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	rs := &recordingSleep{}
	fp := &fakePollable{results: []fetchResult{
		{ready: true, payload: []byte("nope")},
	}}

	_, err := Poll(ctx, fp, &PollOptions{Sleep: rs.sleep})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Poll err = %v, want context.Canceled", err)
	}
	if fp.calls != 0 {
		t.Errorf("fetch calls = %d, want 0", fp.calls)
	}
}

// TestPoll_CustomSchedule — caller-supplied schedule is honoured and capped.
func TestPoll_CustomSchedule(t *testing.T) {
	rs := &recordingSleep{}
	fp := &fakePollable{results: []fetchResult{
		{ready: false},
		{ready: false},
		{ready: false},
		{ready: true, payload: []byte("ok")},
	}}

	custom := []time.Duration{1 * time.Millisecond, 2 * time.Millisecond}
	if _, err := Poll(context.Background(), fp, &PollOptions{
		Schedule: custom,
		Sleep:    rs.sleep,
	}); err != nil {
		t.Fatalf("Poll: %v", err)
	}

	// 4 fetches → 3 sleeps: 1ms, 2ms, 2ms (capped).
	want := []time.Duration{1 * time.Millisecond, 2 * time.Millisecond, 2 * time.Millisecond}
	got := rs.snapshot()
	if len(got) != len(want) {
		t.Fatalf("sleep calls = %v, want %v", got, want)
	}
	for i, d := range want {
		if got[i] != d {
			t.Errorf("sleep[%d] = %v, want %v", i, got[i], d)
		}
	}
}

// TestContextSleep_RespectsCancel — the default sleeper unblocks immediately
// on ctx cancel rather than waiting d.
func TestContextSleep_RespectsCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(10 * time.Millisecond)
		cancel()
	}()

	start := time.Now()
	err := contextSleep(ctx, 5*time.Second)
	elapsed := time.Since(start)

	if !errors.Is(err, context.Canceled) {
		t.Fatalf("contextSleep err = %v, want context.Canceled", err)
	}
	if elapsed > 1*time.Second {
		t.Errorf("contextSleep took %v, expected < 1s (cancel should win)", elapsed)
	}
}

// TestContextSleep_CompletesNormally — finishes after d when ctx stays alive.
func TestContextSleep_CompletesNormally(t *testing.T) {
	if err := contextSleep(context.Background(), 5*time.Millisecond); err != nil {
		t.Fatalf("contextSleep: %v", err)
	}
}

// TestPoll_NilOptsUsesDefaults — sanity check that a nil *PollOptions doesn't
// panic and falls back to defaults. Use a pollable that's ready on first call
// so we don't actually wait 2s.
func TestPoll_NilOptsUsesDefaults(t *testing.T) {
	fp := &fakePollable{results: []fetchResult{
		{ready: true, payload: []byte("immediate")},
	}}
	got, err := Poll(context.Background(), fp, nil)
	if err != nil {
		t.Fatalf("Poll: %v", err)
	}
	if string(got) != "immediate" {
		t.Errorf("payload = %q, want %q", got, "immediate")
	}
}
