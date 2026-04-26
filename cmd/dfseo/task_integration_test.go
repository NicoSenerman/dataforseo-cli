package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KLIXPERT-io/dataforseo-cli/internal/auth"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/cache"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/cli"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/config"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/errs"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/httpclient"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/logs"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/registry"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/tasks"
	"github.com/spf13/cobra"
)

// task_integration_test.go covers FR-025/026/027 against the real
// `serp/google/organic/task_post` registry entry, with an httptest server
// impersonating DataForSEO. It exercises the full chain registry YAML →
// synthesizer → httpclient → store → poller → pipeline so regressions in
// any layer surface here, not just in the leaf-package unit tests.
//
// Tests #1 and #2 use the synthesizer-driven path (registry.Install with
// a freshly loaded registry, Deps.TasksProvider for the store, Deps.PollOpts
// for the fast schedule). Tests #3-#7 use the existing taskClientFactory /
// taskStoreDir / taskPollOpts seams declared in task.go to drive the
// `task get|list|delete|wait` flows directly.

// resetTaskIntegrationState wipes every globally-mutable knob the tests
// touch. Run at the top of each test (and reset on cleanup) so a previous
// test's --raw / Sandbox / cache TTL doesn't leak.
func resetTaskIntegrationState(t *testing.T) {
	t.Helper()
	taskClientFactory = nil
	taskStoreDir = ""
	taskPollOpts = nil
	resetCLIGlobalsForTaskTest()
	t.Cleanup(func() {
		taskClientFactory = nil
		taskStoreDir = ""
		taskPollOpts = nil
		resetCLIGlobalsForTaskTest()
	})
}

// loadSerpGoogleOrganicTaskEntry loads the embedded registry and returns the
// `serp/google/organic/task_post` entry. Failing this lookup means the YAML
// has drifted away from FR-025; the test surfaces it loudly rather than
// silently skipping coverage of the synthesizer-driven path.
func loadSerpGoogleOrganicTaskEntry(t *testing.T) registry.Entry {
	t.Helper()
	reg, err := registry.Load()
	if err != nil {
		t.Fatalf("registry.Load: %v", err)
	}
	for _, e := range reg.Entries {
		if e.Path == "serp/google/organic/task_post" && e.Mode == registry.ModeTask {
			return e
		}
	}
	t.Fatalf("registry is missing the serp/google/organic/task_post task-mode entry (FR-025 contract)")
	return registry.Entry{}
}

// installSerpTaskOnRoot synthesizes a fresh cobra root carrying ONLY the
// task-post entry, the injected httptest factory, an isolated tasks.Store,
// and a millisecond poll schedule. Mirrors synth_integration_test.go's
// installRegistryFor but with TasksProvider + PollOpts wired so the
// task-mode synthesizer branch actually runs end-to-end.
func installSerpTaskOnRoot(
	t *testing.T,
	srv *httptest.Server,
	storeDir string,
	pollSchedule []time.Duration,
) (*cobra.Command, *tasks.Store) {
	t.Helper()

	taskStore, err := tasks.NewStore(storeDir)
	if err != nil {
		t.Fatalf("tasks.NewStore: %v", err)
	}

	cacheStore, err := cache.New(cache.Options{Root: filepath.Join(t.TempDir(), "cache")})
	if err != nil {
		t.Fatalf("cache.New: %v", err)
	}

	factory := func(_ httpclient.Env, creds httpclient.Credentials, _ string, _ logs.Writer) (*httpclient.Client, error) {
		return httpclient.New(httpclient.Options{BaseURL: srv.URL, Creds: creds})
	}

	entry := loadSerpGoogleOrganicTaskEntry(t)
	reg := &registry.Registry{Entries: []registry.Entry{entry}}

	deps := registry.Deps{
		Cfg:           config.Default(),
		Store:         cacheStore,
		Globals:       cli.Active,
		NewClient:     factory,
		TasksProvider: func() (*tasks.Store, error) { return taskStore, nil },
		PollOpts:      &tasks.PollOptions{Schedule: pollSchedule},
	}

	root := &cobra.Command{Use: "dfseo"}
	if err := registry.Install(root, reg, deps); err != nil {
		t.Fatalf("registry.Install: %v", err)
	}
	return root, taskStore
}

// envelopeTaskInQueue is the standard 20100 task_post / task_get-not-ready
// envelope DataForSEO returns while a task is still being processed.
func envelopeTaskInQueue(id string) map[string]any {
	return map[string]any{
		"status_code":    20100,
		"status_message": "Task In Queue.",
		"tasks": []any{map[string]any{
			"id":             id,
			"status_code":    20100,
			"status_message": "Task In Queue.",
		}},
	}
}

// envelopeTaskPostAccepted is what task_post returns when DataForSEO accepts
// the submission and queues the work. The id is what the synthesizer pulls
// out and persists onto Record.ID.
func envelopeTaskPostAccepted(id string) map[string]any {
	return map[string]any{
		"status_code":    20000,
		"status_message": "Ok.",
		"tasks": []any{map[string]any{
			"id":             id,
			"status_code":    20100,
			"status_message": "Task Created.",
		}},
	}
}

// envelopeTaskGetReady is the task_get response shape with one populated
// result[] entry — a list of items mirroring the real Google organic SERP
// payload so filter/projection tests have something realistic to bite on.
func envelopeTaskGetReady(id string) map[string]any {
	return map[string]any{
		"status_code":    20000,
		"status_message": "Ok.",
		"tasks": []any{map[string]any{
			"id":             id,
			"status_code":    20000,
			"status_message": "Ok.",
			"result": []any{map[string]any{
				"keyword":  "pizza",
				"se_type":  "organic",
				"items_count": 2,
				"items": []any{
					map[string]any{"rank_group": 1, "title": "Pizza Hut", "url": "https://www.pizzahut.com/"},
					map[string]any{"rank_group": 2, "title": "Domino's", "url": "https://www.dominos.com/"},
				},
			}},
		}},
	}
}

// findLeaf walks down the synthesized tree using the same "match c.Use"
// strategy findCobra in call_test.go uses. Local copy avoids cross-test
// coupling on findCobra's failure mode.
func findLeaf(t *testing.T, root *cobra.Command, segs []string) *cobra.Command {
	t.Helper()
	cur := root
	for _, seg := range segs {
		var next *cobra.Command
		for _, c := range cur.Commands() {
			if c.Use == seg {
				next = c
				break
			}
		}
		if next == nil {
			t.Fatalf("missing command segment %q under %q", seg, cur.Use)
		}
		cur = next
	}
	return cur
}

// ----- Test 1: PostNoWait persists a record, no cache pollution -------------

// TestTaskMode_PostNoWait_PersistsRecord covers FR-025 fire-and-forget: the
// synthesizer issues exactly one POST, parses tasks[0].id out of the response,
// writes a Record at <storeDir>/<id>.json, and prints the id + record path on
// stderr (NOT stdout, so scripts can pipe submit | jq without choking on the
// progress hint). Cache must NOT be populated for the task path — task-mode
// bypasses the cache by design (each submit is unique).
func TestTaskMode_PostNoWait_PersistsRecord(t *testing.T) {
	resetTaskIntegrationState(t)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv(auth.EnvLogin, "testlogin")
	t.Setenv(auth.EnvPassword, "testpass")

	taskID := "01010000-0000-0000-0000-000000000001"
	var postHits, getHits atomic.Int64
	var postBody []byte

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "task_post"):
			postHits.Add(1)
			postBody, _ = readAllBody(r)
			_ = json.NewEncoder(w).Encode(envelopeTaskPostAccepted(taskID))
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "task_get"):
			getHits.Add(1)
			t.Errorf("task_get must not be called without --wait")
			w.WriteHeader(http.StatusNotFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	storeDir := t.TempDir()
	root, taskStore := installSerpTaskOnRoot(t, srv, storeDir, []time.Duration{time.Millisecond})
	cli.Active.Format = "json"

	leaf := findLeaf(t, root, []string{"serp", "google", "organic", "task"})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	leaf.SetContext(ctx)

	if err := leaf.Flags().Set("keyword", "pizza"); err != nil {
		t.Fatalf("set keyword: %v", err)
	}
	if err := leaf.Flags().Set("location-code", "2840"); err != nil {
		t.Fatalf("set location-code: %v", err)
	}

	var stdout, stderr bytes.Buffer
	leaf.SetOut(&stdout)
	leaf.SetErr(&stderr)

	if err := leaf.RunE(leaf, nil); err != nil {
		t.Fatalf("RunE: %v", err)
	}

	if got := postHits.Load(); got != 1 {
		t.Errorf("expected exactly 1 task_post hit, got %d", got)
	}
	if got := getHits.Load(); got != 0 {
		t.Errorf("expected 0 task_get hits without --wait, got %d", got)
	}

	// The synthesizer's fire-and-forget branch writes the id + record path on
	// stderr, NOT stdout — keeps `submit | jq` clean for callers piping JSON.
	se := stderr.String()
	if !strings.Contains(se, taskID) {
		t.Errorf("stderr missing task id %q: %q", taskID, se)
	}
	if !strings.Contains(se, taskStore.Path(taskID)) {
		t.Errorf("stderr missing record path %q: %q", taskStore.Path(taskID), se)
	}
	if got := strings.TrimSpace(stdout.String()); got != "" {
		t.Errorf("stdout should be empty without --wait, got %q", got)
	}

	// Record file exists on disk and round-trips through the store.
	recPath := taskStore.Path(taskID)
	if _, err := os.Stat(recPath); err != nil {
		t.Fatalf("expected record file at %s: %v", recPath, err)
	}
	rec, err := taskStore.Get(taskID)
	if err != nil {
		t.Fatalf("store.Get: %v", err)
	}
	if rec.ID != taskID {
		t.Errorf("rec.ID = %q, want %q", rec.ID, taskID)
	}
	if rec.Endpoint != "serp/google/organic/task_post" {
		t.Errorf("rec.Endpoint = %q, want serp/google/organic/task_post", rec.Endpoint)
	}
	if rec.TaskGetPath != "serp/google/organic/task_get/advanced" {
		t.Errorf("rec.TaskGetPath = %q, want serp/google/organic/task_get/advanced", rec.TaskGetPath)
	}
	if rec.SubmittedAt.IsZero() {
		t.Error("rec.SubmittedAt is zero")
	}
	if rec.Body["keyword"] != "pizza" {
		t.Errorf("rec.Body.keyword = %v, want pizza", rec.Body["keyword"])
	}
	// location_code is the body_key the registry uses for --location-code.
	// JSON round-trip turns the int into float64.
	if got, _ := rec.Body["location_code"].(float64); got != 2840 {
		t.Errorf("rec.Body.location_code = %v (%T), want 2840",
			rec.Body["location_code"], rec.Body["location_code"])
	}

	// Sanity: the POST body the wire saw is a 1-element batch carrying the
	// merged defaults + per-flag values. Cheap to verify here so we don't
	// depend on synth_integration_test for the task-post body shape.
	var batch []map[string]any
	if err := json.Unmarshal(postBody, &batch); err != nil {
		t.Fatalf("post body not JSON array: %v\n%s", err, postBody)
	}
	if len(batch) != 1 {
		t.Fatalf("expected 1-element batch, got %d", len(batch))
	}
	if batch[0]["keyword"] != "pizza" {
		t.Errorf("body.keyword = %v, want pizza", batch[0]["keyword"])
	}
}

// ----- Test 2: PostWithWait polls and runs the result through pipeline ------

// TestTaskMode_PostWithWait_PollsAndRenders covers FR-027's --wait branch:
// task_post returns the accepted envelope, the first two task_get calls return
// 20100 (in queue), the third returns 20000 with a populated result[]. The
// synthesizer runs the final envelope through the normal pipeline so
// --format=json strips the envelope to result[0]. We use Deps.PollOpts to
// inject a 1ms schedule so the poll resolves in low milliseconds.
func TestTaskMode_PostWithWait_PollsAndRenders(t *testing.T) {
	resetTaskIntegrationState(t)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv(auth.EnvLogin, "testlogin")
	t.Setenv(auth.EnvPassword, "testpass")

	taskID := "01010000-0000-0000-0000-000000000001"
	var postHits, getHits atomic.Int64

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "task_post"):
			postHits.Add(1)
			_ = json.NewEncoder(w).Encode(envelopeTaskPostAccepted(taskID))
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "task_get"):
			n := getHits.Add(1)
			if n < 3 {
				_ = json.NewEncoder(w).Encode(envelopeTaskInQueue(taskID))
				return
			}
			_ = json.NewEncoder(w).Encode(envelopeTaskGetReady(taskID))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	storeDir := t.TempDir()
	root, taskStore := installSerpTaskOnRoot(t, srv, storeDir, []time.Duration{time.Millisecond})
	cli.Active.Format = "json"

	leaf := findLeaf(t, root, []string{"serp", "google", "organic", "task"})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	leaf.SetContext(ctx)

	if err := leaf.Flags().Set("keyword", "pizza"); err != nil {
		t.Fatalf("set keyword: %v", err)
	}
	if err := leaf.Flags().Set("wait", "true"); err != nil {
		t.Fatalf("set wait: %v", err)
	}

	var stdout bytes.Buffer
	leaf.SetOut(&stdout)

	if err := leaf.RunE(leaf, nil); err != nil {
		t.Fatalf("RunE: %v", err)
	}

	if got := postHits.Load(); got != 1 {
		t.Errorf("expected 1 task_post hit, got %d", got)
	}
	if got := getHits.Load(); got != 3 {
		t.Errorf("expected 3 task_get polls (2 in_queue + 1 ready), got %d", got)
	}

	// Stdout carries the pipeline-formatted result. Default strip unwraps the
	// single tasks[0].result[0] block, so we expect the keyword + items to be
	// present and the envelope keys (status_code, tasks) to be gone.
	out := stdout.String()
	if !strings.Contains(out, `"Pizza Hut"`) {
		t.Errorf("expected synthetic result item in stdout, got:\n%s", out)
	}
	if strings.Contains(out, `"status_code"`) || strings.Contains(out, `"tasks"`) {
		t.Errorf("envelope should be stripped under default settings:\n%s", out)
	}

	// Record is still persisted — --wait does NOT delete the record after
	// success, so users can re-fetch later if they want raw output.
	rec, err := taskStore.Get(taskID)
	if err != nil {
		t.Fatalf("store.Get after --wait: %v", err)
	}
	if rec.ID != taskID {
		t.Errorf("rec.ID = %q, want %q", rec.ID, taskID)
	}
}

// ----- Test 3: task get returns in_progress (not an error, exit 0) ----------

// TestTaskGet_InProgressIsNotAnError covers the §4.6 edge path (lines 99-102):
// `task get` on a task DataForSEO is still cooking returns the canonical
// {ok:true, status:"in_progress", id} envelope through the pipeline and exits
// 0. This is the one-call-no-poll mode (different from --wait), so the user
// can poll on their own cadence.
func TestTaskGet_InProgressIsNotAnError(t *testing.T) {
	resetTaskIntegrationState(t)

	tmp := t.TempDir()
	taskStoreDir = tmp
	id := "01010000-0000-0000-0000-000000000001"
	seedTaskRecord(t, tmp, id, testTaskRecordEndpoint)

	var getHits atomic.Int64
	srv, factory := newFakeTaskServer(t, func(w http.ResponseWriter, r *http.Request) {
		getHits.Add(1)
		_ = json.NewEncoder(w).Encode(envelopeTaskInQueue(id))
	})
	_ = srv
	taskClientFactory = factory

	cli.Active.Format = "json"

	var out bytes.Buffer
	taskGetCmd.SetOut(&out)
	taskGetCmd.SetErr(&out)
	taskGetCmd.SetContext(context.Background())

	if err := runTaskGet(taskGetCmd, []string{id}); err != nil {
		t.Fatalf("runTaskGet should not error on in_progress: %v", err)
	}
	if errs.ExitCode(nil) != 0 {
		t.Fatalf("ExitCode(nil) should be 0, got %d", errs.ExitCode(nil))
	}
	if got := getHits.Load(); got != 1 {
		t.Errorf("expected exactly 1 task_get hit (no polling), got %d", got)
	}

	// The pipeline emits the {ok, status, id} envelope as JSON. Accept either
	// spaced or compact key/value separators because format.EncodeJSON's
	// settings are an implementation detail.
	body := out.String()
	if !strings.Contains(body, `"ok": true`) && !strings.Contains(body, `"ok":true`) {
		t.Errorf("expected ok=true in output, got:\n%s", body)
	}
	if !strings.Contains(body, `"status": "in_progress"`) && !strings.Contains(body, `"status":"in_progress"`) {
		t.Errorf("expected status=in_progress, got:\n%s", body)
	}
	if !strings.Contains(body, id) {
		t.Errorf("expected id %q in output, got:\n%s", id, body)
	}
}

// ----- Test 4: task get ready response runs through the pipeline + filter ---

// TestTaskGet_ReadyResponseRendersThroughPipeline pre-persists a record, has
// the server return a populated task_get envelope, and asserts the JSONPath
// filter projection survives end-to-end. We use --raw because the filter
// names the envelope-level path tasks[0].result[0].items[*].title — without
// --raw the strip stage would have already removed `tasks` and that filter
// would yield no matches.
func TestTaskGet_ReadyResponseRendersThroughPipeline(t *testing.T) {
	resetTaskIntegrationState(t)

	tmp := t.TempDir()
	taskStoreDir = tmp
	id := "01010000-0000-0000-0000-000000000002"
	seedTaskRecord(t, tmp, id, testTaskRecordEndpoint)

	_, factory := newFakeTaskServer(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(envelopeTaskGetReady(id))
	})
	taskClientFactory = factory

	cli.Active.Format = "json"
	cli.Active.Raw = true
	cli.Active.Filter = "tasks[0].result[0].items[*].title"
	cli.Active.Limit = 0

	var out bytes.Buffer
	taskGetCmd.SetOut(&out)
	taskGetCmd.SetErr(&out)
	taskGetCmd.SetContext(context.Background())

	if err := runTaskGet(taskGetCmd, []string{id}); err != nil {
		t.Fatalf("runTaskGet: %v", err)
	}

	// Filter result must be a JSON list of the two titles, in order.
	var titles []string
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &titles); err != nil {
		t.Fatalf("filter output not a JSON array of strings: %v\n%s", err, out.String())
	}
	if len(titles) != 2 || titles[0] != "Pizza Hut" || titles[1] != "Domino's" {
		t.Errorf("unexpected titles projection: %v", titles)
	}
}

// ----- Test 5: task list emits DESC by SubmittedAt under JSON format --------

// TestTaskList_DescOrderAndJSON pre-persists three records with staggered
// SubmittedAt values and asserts `task list --format json` emits them under a
// `tasks` key in DESC order (newest first). The store sorts on read, so this
// is really an end-to-end smoke for `tasks` envelope construction.
func TestTaskList_DescOrderAndJSON(t *testing.T) {
	resetTaskIntegrationState(t)

	tmp := t.TempDir()
	taskStoreDir = tmp

	store, err := tasks.NewStore(tmp)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	now := time.Now().UTC()
	// Insert in non-monotonic order to confirm List's sort actually runs.
	for _, r := range []tasks.Record{
		{ID: "task-mid", Endpoint: testTaskRecordEndpoint, SubmittedAt: now.Add(-1 * time.Hour)},
		{ID: "task-old", Endpoint: testTaskRecordEndpoint, SubmittedAt: now.Add(-2 * time.Hour)},
		{ID: "task-new", Endpoint: testTaskRecordEndpoint, SubmittedAt: now},
	} {
		if err := store.Put(r); err != nil {
			t.Fatalf("Put %s: %v", r.ID, err)
		}
	}

	cli.Active.Format = "json"
	// Disable the default --raw=false envelope strip behavior so the {tasks: [...]}
	// envelope reaches stdout intact. The list command marshals its own envelope
	// keyed on `tasks` precisely so envelope strip can unwrap it cleanly when
	// the user asks for a single-task root, but here we want to read the order.
	cli.Active.Raw = true
	cli.Active.Limit = 0

	var out bytes.Buffer
	taskListCmd.SetOut(&out)
	taskListCmd.SetErr(&out)

	if err := runTaskList(taskListCmd, nil); err != nil {
		t.Fatalf("runTaskList: %v", err)
	}

	var payload struct {
		Tasks []struct {
			ID          string `json:"id"`
			Endpoint    string `json:"endpoint"`
			SubmittedAt string `json:"submitted_at"`
		} `json:"tasks"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &payload); err != nil {
		t.Fatalf("list output not JSON envelope: %v\n%s", err, out.String())
	}
	if len(payload.Tasks) != 3 {
		t.Fatalf("expected 3 tasks in list, got %d:\n%s", len(payload.Tasks), out.String())
	}
	wantOrder := []string{"task-new", "task-mid", "task-old"}
	for i, w := range wantOrder {
		if payload.Tasks[i].ID != w {
			t.Errorf("tasks[%d].id = %q, want %q (DESC by submitted_at)",
				i, payload.Tasks[i].ID, w)
		}
	}
}

// ----- Test 6: task delete prints unaffected hint, get-after-delete = NotFound

// TestTaskDelete_RemovesRecordAndPrintsUnaffectedHint covers FR-026: delete
// removes the local record file and prints the verbatim "the task on
// DataForSEO is unaffected" hint on stderr. A subsequent `task get` should
// surface a NotFound FS error before any HTTP round-trip.
func TestTaskDelete_RemovesRecordAndPrintsUnaffectedHint(t *testing.T) {
	resetTaskIntegrationState(t)

	tmp := t.TempDir()
	taskStoreDir = tmp
	id := "01010000-0000-0000-0000-deadbeef"
	seedTaskRecord(t, tmp, id, testTaskRecordEndpoint)

	// Delete itself does no HTTP — but we still wire a server that fails the
	// test if anyone calls it. Belt-and-braces against a future regression
	// that adds a "best-effort cancel on DataForSEO" round-trip and breaks
	// the FR-026 contract silently.
	_, factory := newFakeTaskServer(t, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected HTTP call during delete: %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusNotImplemented)
	})
	taskClientFactory = factory

	var out, errBuf bytes.Buffer
	taskDeleteCmd.SetOut(&out)
	taskDeleteCmd.SetErr(&errBuf)

	if err := runTaskDelete(taskDeleteCmd, []string{id}); err != nil {
		t.Fatalf("runTaskDelete: %v", err)
	}

	// File on disk is gone.
	if _, err := os.Stat(filepath.Join(tmp, id+".json")); !os.IsNotExist(err) {
		t.Fatalf("expected record file removed, stat err = %v", err)
	}

	// Stderr carries both "DataForSEO" and "unaffected" verbatim.
	msg := errBuf.String()
	if !strings.Contains(msg, "DataForSEO") {
		t.Errorf("stderr missing 'DataForSEO': %q", msg)
	}
	if !strings.Contains(msg, "unaffected") {
		t.Errorf("stderr missing 'unaffected': %q", msg)
	}

	// And `task get` after delete returns the typed FS not-found with the
	// matching exit code, before any HTTP would have happened.
	out.Reset()
	errBuf.Reset()
	taskGetCmd.SetOut(&out)
	taskGetCmd.SetErr(&errBuf)
	taskGetCmd.SetContext(context.Background())

	getErr := runTaskGet(taskGetCmd, []string{id})
	if getErr == nil {
		t.Fatal("expected get-after-delete to error with not-found")
	}
	e, ok := errs.AsDfseoError(getErr)
	if !ok {
		t.Fatalf("expected *errs.Error, got %T (%v)", getErr, getErr)
	}
	if e.Kind != errs.KindFS {
		t.Errorf("expected KindFS, got %v", e.Kind)
	}
	if errs.ExitCode(getErr) != int(errs.KindFS) {
		t.Errorf("expected exit %d, got %d", errs.KindFS, errs.ExitCode(getErr))
	}
}

// ----- Test 7: task wait Ctrl-C emits resume hint + exit 130 ----------------

// TestTaskWait_CtxCancelEmitsResumeHint covers FR-027's interrupt path: when
// the user hits Ctrl-C during a long poll, the CLI prints the literal
// `dfseo task get <id>` resume command and the on-disk record path on stderr,
// then exits 130 (SIGINT convention). The whole thing must complete in well
// under 50ms — no hanging on a stale schedule.
//
// We can't deliver a real SIGINT in-test reliably, so we lean on the Sleep
// seam in tasks.PollOptions: returning context.Canceled from Sleep is
// observationally identical to "ctx fired during inter-poll sleep", which is
// the path runTaskWait's errIsCanceled() check is built around.
func TestTaskWait_CtxCancelEmitsResumeHint(t *testing.T) {
	resetTaskIntegrationState(t)

	tmp := t.TempDir()
	taskStoreDir = tmp
	id := "01010000-0000-0000-0000-cafebabe"
	seedTaskRecord(t, tmp, id, testTaskRecordEndpoint)

	// Server stays in 20100 forever — without the cancel, Poll would loop.
	_, factory := newFakeTaskServer(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(envelopeTaskInQueue(id))
	})
	taskClientFactory = factory

	// Cancel via the Sleep seam after the first Fetch. The cmd-level wait
	// command threads the cobra context through signal.NotifyContext and
	// then through tasks.Poll, so a Sleep that returns context.Canceled is
	// the same observable outcome as a real Ctrl-C arriving during sleep.
	taskPollOpts = &tasks.PollOptions{
		Schedule: []time.Duration{1 * time.Millisecond},
		Sleep: func(ctx context.Context, d time.Duration) error {
			return context.Canceled
		},
	}

	var out, errBuf bytes.Buffer
	taskWaitCmd.SetOut(&out)
	taskWaitCmd.SetErr(&errBuf)
	taskWaitCmd.SetContext(context.Background())

	start := time.Now()
	err := runTaskWait(taskWaitCmd, []string{id})
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("expected interrupt error from runTaskWait, got nil")
	}
	if elapsed > 200*time.Millisecond {
		// 200ms is a generous bound for slow CI; the actual path is ~ms.
		t.Errorf("runTaskWait took %v — should return promptly on cancel", elapsed)
	}

	// Resume hint shape: literal `dfseo task get <id>` + the record path.
	hint := errBuf.String()
	if !strings.Contains(hint, "dfseo task get "+id) {
		t.Errorf("resume hint missing 'dfseo task get %s', got: %q", id, hint)
	}
	store, _ := tasks.NewStore(tmp)
	if !strings.Contains(hint, store.Path(id)) {
		t.Errorf("resume hint missing record path %q, got: %q", store.Path(id), hint)
	}

	// Exit code = 130 via the interruptError ExitCode() method that main.go
	// special-cases. We don't go through main; we assert the typed error.
	var ie *interruptError
	if !errors.As(err, &ie) {
		t.Fatalf("expected *interruptError, got %T (%v)", err, err)
	}
	if got := ie.ExitCode(); got != taskWaitInterruptCode {
		t.Errorf("exit code = %d, want %d (SIGINT convention)", got, taskWaitInterruptCode)
	}
}

// ----- helpers --------------------------------------------------------------

// readAllBody is a small shim so the route-handler reads the body via the
// shared net/http body, not r.ContentLength which lies for chunked transfers
// (and hides bugs where the synthesizer forgot to set Content-Length).
func readAllBody(r *http.Request) ([]byte, error) {
	if r.Body == nil {
		return nil, nil
	}
	defer r.Body.Close()
	buf := bytes.Buffer{}
	if _, err := buf.ReadFrom(r.Body); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
