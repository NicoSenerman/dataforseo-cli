package httpclient

import (
	"context"
	"time"

	"github.com/KLIXPERT-io/dataforseo-cli/internal/errs"
)

// retrySchedule is the base backoff series (before jitter). 500ms → 1s → 2s,
// capped at 4s for any further attempts. MaxRetries (default 3) means at most
// two sleeps — extra slots protect against overflow if the cap is ever raised.
var retrySchedule = []time.Duration{
	500 * time.Millisecond,
	1 * time.Second,
	2 * time.Second,
	4 * time.Second,
}

// withRetry invokes fn up to c.maxRetries times. fn returns (retry, err):
// retry=true + err!=nil sleeps and tries again; retry=false terminates.
// Each sleep honors ctx cancellation; the last attempt's error is the final
// return value.
func (c *Client) withRetry(ctx context.Context, fn func(attempt int) (bool, error)) error {
	var lastErr error
	for attempt := 0; attempt < c.maxRetries; attempt++ {
		retry, err := fn(attempt)
		if err == nil {
			return nil
		}
		lastErr = err
		if !retry || attempt == c.maxRetries-1 {
			return err
		}

		if c.noBackoff {
			// Still honor ctx cancellation — a test that cancels mid-retry
			// should see the cancel, not spin through all attempts.
			if err := ctx.Err(); err != nil {
				return lastErr
			}
			continue
		}
		delay := c.backoffFor(attempt)
		select {
		case <-ctx.Done():
			// Prefer the more informative causal error: a cancellation
			// surfaced mid-retry is usually less useful than the HTTP
			// failure that led us to sleep.
			if ctxErr := ctx.Err(); ctxErr != nil && lastErr == nil {
				return errs.NewNetwork(ctxErr.Error())
			}
			return lastErr
		case <-c.sleepChan(delay):
		}
	}
	return lastErr
}

// backoffFor returns the delay for attempt N with ±20% jitter applied.
// attempt is 0-indexed — the first retry uses retrySchedule[0].
func (c *Client) backoffFor(attempt int) time.Duration {
	base := retrySchedule[len(retrySchedule)-1]
	if attempt < len(retrySchedule) {
		base = retrySchedule[attempt]
	}
	// ±20% jitter: multiply by [0.8, 1.2).
	jitter := 0.8 + 0.4*c.rng.Float64()
	return time.Duration(float64(base) * jitter)
}

// sleepChan returns a channel that fires after d. Abstracted for testability
// in case we later want to inject a fake timer; the clock hook on Client is
// already piped through for that purpose.
func (c *Client) sleepChan(d time.Duration) <-chan time.Time {
	return time.After(d)
}
