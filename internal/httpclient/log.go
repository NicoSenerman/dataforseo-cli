package httpclient

import (
	"context"
	"encoding/json"
	"time"

	"github.com/KLIXPERT-io/dataforseo-cli/internal/logs"
)

// cacheStateKey is the unexported context key carrying the (caller-known)
// cache state for the current HTTP attempt. The httpclient itself has no
// cache visibility — synthesize.go and call.go know whether they bypassed
// or missed; they tag the request ctx so the emitted Entry is faithful.
type cacheStateKey struct{}

// WithCacheState annotates ctx with the cache state that should appear on
// any Entry the client emits for HTTP work performed under this ctx. The
// caller passes this for cache-miss and bypass paths; cache-hit paths
// never invoke the http client at all (they emit their own Entry from
// the synthesizer/call layer).
func WithCacheState(ctx context.Context, state logs.CacheState) context.Context {
	return context.WithValue(ctx, cacheStateKey{}, state)
}

// cacheStateFromCtx returns the tagged state, defaulting to "miss" when
// untagged. We pick "miss" rather than "bypass" because the hot path is
// "synthesizer found no cached entry" — bypass requires --no-cache and is
// always explicitly tagged.
func cacheStateFromCtx(ctx context.Context) logs.CacheState {
	if ctx == nil {
		return logs.CacheMiss
	}
	if v, ok := ctx.Value(cacheStateKey{}).(logs.CacheState); ok && v != "" {
		return v
	}
	return logs.CacheMiss
}

// emitLogEntry stamps and submits one logs.Entry per HTTP call completion.
// Called from a deferred lambda in do() so it runs even on retry-exhausted
// errors. respBody/respStatus are the final values (last attempt).
func (c *Client) emitLogEntry(ctx context.Context, endpoint string, respBody []byte, respStatus int, latency time.Duration) {
	if c.logger == nil {
		return
	}
	credits := extractCost(respBody)
	c.logger.Write(ctx, logs.Entry{
		TS:         c.clock().UTC(),
		Cmd:        c.cmd,
		Env:        string(c.env),
		Endpoint:   endpoint,
		Cache:      cacheStateFromCtx(ctx),
		Credits:    credits,
		LatencyMS:  latency.Milliseconds(),
		StatusCode: respStatus,
		SizeBytes:  int64(len(respBody)),
	})
}

// extractCost pulls the top-level "cost" float from the DataForSEO
// envelope. Missing, malformed, or empty bodies → 0.
func extractCost(body []byte) float64 {
	if len(body) == 0 {
		return 0
	}
	var env struct {
		Cost float64 `json:"cost"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return 0
	}
	return env.Cost
}
