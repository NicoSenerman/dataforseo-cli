package batch

import (
	"encoding/json"
	"testing"
)

// TestMerge_TwoChunks confirms two single-task envelopes concatenate their
// result[] arrays under one synthetic task with id="batch".
func TestMerge_TwoChunks(t *testing.T) {
	a := []byte(`{
	  "status_code": 20000,
	  "status_message": "Ok.",
	  "tasks": [{"id":"t1","result":[{"target":"a","rank":10},{"target":"b","rank":20}]}]
	}`)
	b := []byte(`{
	  "status_code": 20000,
	  "tasks": [{"id":"t2","result":[{"target":"c","rank":30}]}]
	}`)
	merged, err := Merge([][]byte{a, b})
	if err != nil {
		t.Fatalf("Merge: %v", err)
	}
	var env map[string]any
	if err := json.Unmarshal(merged, &env); err != nil {
		t.Fatalf("merged not JSON: %v\n%s", err, merged)
	}
	tasks := env["tasks"].([]any)
	if len(tasks) != 1 {
		t.Fatalf("merged tasks len = %d, want 1", len(tasks))
	}
	task := tasks[0].(map[string]any)
	if task["id"] != "batch" {
		t.Errorf("task.id = %v, want \"batch\"", task["id"])
	}
	results := task["result"].([]any)
	if len(results) != 3 {
		t.Errorf("merged results len = %d, want 3", len(results))
	}
	got := []string{
		results[0].(map[string]any)["target"].(string),
		results[1].(map[string]any)["target"].(string),
		results[2].(map[string]any)["target"].(string),
	}
	want := []string{"a", "b", "c"}
	for i := range got {
		if got[i] != want[i] {
			t.Errorf("results[%d] = %q, want %q", i, got[i], want[i])
		}
	}
	// tasks_count should reflect the number of source envelopes (chunks).
	if got, want := env["tasks_count"], float64(2); got != want {
		t.Errorf("tasks_count = %v, want %v", got, want)
	}
}

// TestMerge_PreservesEnvelopeMetadata: status_code, status_message, version
// taken from the first envelope; cost summed across all envelopes.
func TestMerge_PreservesEnvelopeMetadata(t *testing.T) {
	a := []byte(`{"status_code":20000,"status_message":"Ok.","version":"3.0","cost":0.01,"tasks":[{"result":[{"k":"a"}]}]}`)
	b := []byte(`{"status_code":20000,"status_message":"Ok.","version":"3.0","cost":0.02,"tasks":[{"result":[{"k":"b"}]}]}`)
	merged, err := Merge([][]byte{a, b})
	if err != nil {
		t.Fatalf("Merge: %v", err)
	}
	var env map[string]any
	if err := json.Unmarshal(merged, &env); err != nil {
		t.Fatalf("merged not JSON: %v", err)
	}
	if env["status_message"] != "Ok." {
		t.Errorf("status_message lost: %v", env["status_message"])
	}
	// cost is encoded as %g; 0.03 round-trips fine through json.Number.
	if got := env["cost"]; got != 0.03 {
		t.Errorf("cost = %v (%T), want 0.03", got, got)
	}
}

// TestMerge_EmptyBodies returns "null" so the caller can still feed something
// to the pipeline. Realistically this only happens when every chunk failed
// AND we still asked Merge to run, which the synthesizer doesn't do.
func TestMerge_EmptyBodies(t *testing.T) {
	merged, err := Merge(nil)
	if err != nil {
		t.Fatalf("Merge: %v", err)
	}
	if string(merged) != "null" {
		t.Errorf("merged = %q, want \"null\"", merged)
	}
}

// TestMerge_TaskWithoutResult: a task that has no result[] (or null) is
// silently skipped so the merge stays clean. Validates we don't accidentally
// inject a nil into the merged result list.
func TestMerge_TaskWithoutResult(t *testing.T) {
	a := []byte(`{"tasks":[{"id":"t1","result":[{"k":"a"}]}]}`)
	b := []byte(`{"tasks":[{"id":"t2","result":null}]}`)
	c := []byte(`{"tasks":[{"id":"t3","result":[{"k":"c"}]}]}`)
	merged, err := Merge([][]byte{a, b, c})
	if err != nil {
		t.Fatalf("Merge: %v", err)
	}
	var env map[string]any
	_ = json.Unmarshal(merged, &env)
	results := env["tasks"].([]any)[0].(map[string]any)["result"].([]any)
	if len(results) != 2 {
		t.Errorf("merged results len = %d, want 2 (null result skipped)", len(results))
	}
}

// TestMerge_InvalidJSON returns a structured error rather than crashing on a
// chunk that somehow returned non-JSON. The synthesizer would already have
// captured this as a chunk error normally; Merge is the safety net.
func TestMerge_InvalidJSON(t *testing.T) {
	if _, err := Merge([][]byte{[]byte("not json")}); err == nil {
		t.Fatal("expected error for invalid chunk envelope")
	}
}
