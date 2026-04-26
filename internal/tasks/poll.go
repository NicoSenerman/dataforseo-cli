// Package tasks contains helpers for DataForSEO task-mode endpoints (FR-027):
// the resume store (store.go) and the exponential-backoff poller below.
//
// Poll is transport-agnostic on purpose. The cmd layer wires it around an HTTP
// client that hits /task_get/<id>; this file imports nothing beyond the std
// library so it stays trivial to fake in tests.
package tasks

import (
	"context"
	"time"
)

// Pollable is anything that can answer "is the task ready?". Implementations
// typically issue a single HTTP request to /task_get/<id> and decode the
// response. Returning (true, payload, nil) ends the loop and Poll returns
// payload to the caller.
type Pollable interface {
	Fetch(ctx context.Context) (ready bool, payload []byte, err error)
}

// PollOptions overrides the polling schedule and the sleeper. Tests inject a
// fake Sleep so they run in milliseconds rather than minutes.
//
// A nil *PollOptions (or zero-value fields) falls back to DefaultSchedule and
// contextSleep.
type PollOptions struct {
	// Schedule is the inter-call sleep durations. Index i is the sleep
	// AFTER the (i+1)th Fetch call. When the index runs past the end of
	// the slice, Poll repeats the last entry indefinitely (capped backoff).
	Schedule []time.Duration

	// Sleep blocks for d or returns ctx.Err() if ctx cancels. Defaults to
	// contextSleep.
	Sleep func(ctx context.Context, d time.Duration) error
}

// DefaultSchedule is the FR-027 backoff: 2s, 4s, 8s, 16s, 30s — and 30s
// thereafter (Poll repeats the last entry once exhausted).
//
// Declared as a var (not const) so tests can swap it via PollOptions.Schedule
// without mutating package state.
var DefaultSchedule = []time.Duration{
	2 * time.Second,
	4 * time.Second,
	8 * time.Second,
	16 * time.Second,
	30 * time.Second,
}

// Poll calls p.Fetch repeatedly until it reports ready, ctx is cancelled, or
// Fetch returns an error. The first call is immediate (no initial sleep);
// subsequent calls are spaced by schedule[min(i, len(schedule)-1)] where i is
// the zero-based index of the upcoming sleep.
//
// Errors from Fetch are returned verbatim — the caller decides whether they
// are retriable. Context cancellation returns ctx.Err() (typically
// context.Canceled or context.DeadlineExceeded); the cmd layer translates
// that into the FR-027 Ctrl-C resume hint.
func Poll(ctx context.Context, p Pollable, opts *PollOptions) ([]byte, error) {
	schedule := DefaultSchedule
	sleep := contextSleep
	if opts != nil {
		if len(opts.Schedule) > 0 {
			schedule = opts.Schedule
		}
		if opts.Sleep != nil {
			sleep = opts.Sleep
		}
	}

	// Defensive: an empty schedule would mean "no sleep, ever", which
	// would hammer the API. Fall back to DefaultSchedule.
	if len(schedule) == 0 {
		schedule = DefaultSchedule
	}

	for i := 0; ; i++ {
		// Honour ctx before each attempt so a cancellation between
		// sleeps doesn't sneak in another Fetch.
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		ready, payload, err := p.Fetch(ctx)
		if err != nil {
			return nil, err
		}
		if ready {
			return payload, nil
		}

		// Pick the sleep for the upcoming attempt. Cap at the last
		// schedule entry (FR-027 says 30s thereafter).
		idx := i
		if idx >= len(schedule) {
			idx = len(schedule) - 1
		}
		if err := sleep(ctx, schedule[idx]); err != nil {
			return nil, err
		}
	}
}

// contextSleep blocks for d or returns ctx.Err() if ctx cancels first. Uses
// time.NewTimer (not time.After) so the timer is freed immediately on cancel
// instead of leaking until d elapses.
func contextSleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		// Still respect cancellation even for zero-duration sleeps.
		if err := ctx.Err(); err != nil {
			return err
		}
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
