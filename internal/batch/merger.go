package batch

import (
	"bytes"
	"encoding/json"
	"fmt"

	"github.com/KLIXPERT-io/dataforseo-cli/internal/errs"
)

// Merge concatenates the result[] arrays from per-chunk DataForSEO envelopes
// into a single envelope-shaped JSON document, suitable for the existing
// pipeline.Run envelope strip + filter + format chain.
//
// Strategy: keep the first envelope's top-level metadata (status_code,
// status_message, version, time, cost, tasks_count, tasks_error), then walk
// every envelope's tasks[] and merge their result[] arrays into one logical
// task with id="batch", status_code=20000. Per-chunk task-level errors are
// already surfaced via ChunkResult.Err and fold into the partial-failure
// summary; here we only concatenate successful payloads.
//
// Why a single synthetic task[] entry? The pipeline's envelope-strip stage
// (FR-012) treats N tasks each with M results as "concat all result arrays"
// — the same shape we want. By emitting one task with the merged result[],
// the rest of the pipeline (filter, default-fields, limit, format) Just
// Works without special-casing batch output.
//
// bodies must contain only successful responses (caller filters out errors
// before calling Merge). An empty bodies slice returns ([]byte("null"), nil)
// so the caller can still feed something to the pipeline.
func Merge(bodies [][]byte) ([]byte, error) {
	if len(bodies) == 0 {
		return []byte("null"), nil
	}

	mergedResults := make([]any, 0, len(bodies))
	var topStatusCode any
	var topStatusMsg any
	var topVersion any

	var totalCost float64
	costSeen := false

	for i, raw := range bodies {
		var env map[string]any
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		if err := dec.Decode(&env); err != nil {
			return nil, errs.NewAPI(0,
				fmt.Sprintf("merge: chunk %d response was not valid JSON envelope", i), "")
		}
		if topStatusCode == nil {
			topStatusCode = env["status_code"]
			topStatusMsg = env["status_message"]
			topVersion = env["version"]
		}
		if c, ok := env["cost"].(json.Number); ok {
			if f, err := c.Float64(); err == nil {
				totalCost += f
				costSeen = true
			}
		}
		// Walk every task and pull its result[] into the merged list.
		// DataForSEO conventionally returns a single task per request when
		// the body is a one-element array (which the synthesizer always
		// sends), but we handle multi-task envelopes too for forward-compat.
		tasks, _ := env["tasks"].([]any)
		for _, t := range tasks {
			tm, ok := t.(map[string]any)
			if !ok {
				continue
			}
			res, _ := tm["result"].([]any)
			if len(res) == 0 {
				continue
			}
			mergedResults = append(mergedResults, res...)
		}
	}

	out := map[string]any{
		"status_code":    deflt(topStatusCode, json.Number("20000")),
		"status_message": deflt(topStatusMsg, "Ok."),
		"tasks_count":    len(bodies),
		"tasks_error":    0,
		"tasks": []any{map[string]any{
			"id":          "batch",
			"status_code": json.Number("20000"),
			"result":      mergedResults,
		}},
	}
	if topVersion != nil {
		out["version"] = topVersion
	}
	if costSeen {
		// json.Number for cost so the pipeline preserves the precision the
		// rest of the envelope keys carry.
		out["cost"] = json.Number(fmt.Sprintf("%g", totalCost))
	}

	buf, err := json.Marshal(out)
	if err != nil {
		return nil, errs.NewAPI(0,
			fmt.Sprintf("merge: re-encode envelope: %v", err), "")
	}
	return buf, nil
}

// deflt returns v unless it is nil, in which case fallback is used. Avoids
// the encoding/json zero-value gotcha where omitting a key marshals as null.
func deflt(v, fallback any) any {
	if v == nil {
		return fallback
	}
	return v
}
