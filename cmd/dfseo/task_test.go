package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KLIXPERT-io/dataforseo-cli/internal/cli"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/errs"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/httpclient"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/tasks"
)

// Each test sets up its own httptest server + temp store directory and resets
// the package-level test seams (taskClientFactory / taskStoreDir / taskPollOpts)
// in defer so tests don't leak state into each other.

const testTaskRecordEndpoint = "serp/google/organic/task_post"

func resetTaskTestState(t *testing.T) {
	t.Helper()
	taskClientFactory = nil
	taskStoreDir = ""
	taskPollOpts = nil
	resetCLIGlobalsForTaskTest()
}

func resetCLIGlobalsForTaskTest() {
	cli.Active.Format = "json"
	cli.Active.Filter = ""
	cli.Active.Raw = false
	cli.Active.Limit = 0
	cli.Active.NoCache = false
	cli.Active.CacheTTL = time.Hour
	cli.Active.Sandbox = false
	cli.Active.Live = true
	cli.Active.Verbose = false
}

// newFakeTaskServer returns an httptest server + a factory that points
// httpclient at it. handler should write the task_get JSON response.
func newFakeTaskServer(t *testing.T, handler http.HandlerFunc) (*httptest.Server, func() (*httpclient.Client, error)) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	factory := func() (*httpclient.Client, error) {
		return httpclient.New(httpclient.Options{
			BaseURL: srv.URL,
			Creds:   httpclient.Credentials{Login: "u", Password: "p"},
		})
	}
	return srv, factory
}

// seedTaskRecord writes a record into the store dir and returns the dir path.
func seedTaskRecord(t *testing.T, dir, id, endpoint string) {
	t.Helper()
	store, err := tasks.NewStore(dir)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	if err := store.Put(tasks.Record{
		ID:          id,
		Endpoint:    endpoint,
		SubmittedAt: time.Now().UTC(),
		Body:        map[string]any{"keyword": "pizza"},
	}); err != nil {
		t.Fatalf("Put: %v", err)
	}
}

// ----- taskGetPath ----------------------------------------------------------

func TestTaskGetPath_Derivation(t *testing.T) {
	cases := []struct {
		in, id, want string
		wantErr      bool
	}{
		{"serp/google/organic/task_post", "abc", "serp/google/organic/task_get/advanced/abc", false},
		{"/serp/google/organic/task_post/", "abc", "serp/google/organic/task_get/advanced/abc", false},
		{"backlinks/bulk_pages_summary/task_post", "x", "backlinks/bulk_pages_summary/task_get/advanced/x", false},
		// Forward-compat: caller already stored the retrieval path.
		{"serp/google/organic/task_get/advanced", "abc", "serp/google/organic/task_get/advanced/abc", false},
		{"serp/google/organic/live/regular", "abc", "", true},
		{"", "abc", "", true},
	}
	for _, c := range cases {
		got, err := taskGetPath(c.in, c.id)
		if c.wantErr {
			if err == nil {
				t.Errorf("taskGetPath(%q) want error, got %q", c.in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("taskGetPath(%q) err: %v", c.in, err)
			continue
		}
		if got != c.want {
			t.Errorf("taskGetPath(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// ----- task get -------------------------------------------------------------

func TestTaskGet_Ready(t *testing.T) {
	resetTaskTestState(t)

	tmp := t.TempDir()
	taskStoreDir = tmp
	seedTaskRecord(t, tmp, "task-1", testTaskRecordEndpoint)

	_, factory := newFakeTaskServer(t, func(w http.ResponseWriter, r *http.Request) {
		// Path should be the derived task_get/advanced/<id>.
		if !strings.Contains(r.URL.Path, "/task_get/advanced/task-1") {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status_code":    20000,
			"status_message": "Ok.",
			"tasks": []any{map[string]any{
				"id":          "task-1",
				"status_code": 20000,
				"result": []any{map[string]any{
					"keyword": "pizza",
					"items":   []any{map[string]any{"rank": 1}},
				}},
			}},
		})
	})
	taskClientFactory = factory

	var out bytes.Buffer
	taskGetCmd.SetOut(&out)
	taskGetCmd.SetErr(&out)
	taskGetCmd.SetContext(context.Background())

	if err := runTaskGet(taskGetCmd, []string{"task-1"}); err != nil {
		t.Fatalf("runTaskGet: %v", err)
	}
	if !strings.Contains(out.String(), "pizza") {
		t.Fatalf("expected ready payload to flow through pipeline, got: %s", out.String())
	}
}

func TestTaskGet_InProgress(t *testing.T) {
	resetTaskTestState(t)

	tmp := t.TempDir()
	taskStoreDir = tmp
	seedTaskRecord(t, tmp, "task-2", testTaskRecordEndpoint)

	_, factory := newFakeTaskServer(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status_code":    20100,
			"status_message": "Task In Queue.",
			"tasks":          []any{map[string]any{"status_code": 20100}},
		})
	})
	taskClientFactory = factory

	var out bytes.Buffer
	taskGetCmd.SetOut(&out)
	taskGetCmd.SetErr(&out)
	taskGetCmd.SetContext(context.Background())

	if err := runTaskGet(taskGetCmd, []string{"task-2"}); err != nil {
		t.Fatalf("runTaskGet should not error on in_progress: %v", err)
	}
	body := out.String()
	if !strings.Contains(body, `"status": "in_progress"`) && !strings.Contains(body, `"status":"in_progress"`) {
		t.Fatalf("expected status:in_progress, got: %s", body)
	}
	if !strings.Contains(body, "task-2") {
		t.Fatalf("expected id to be present, got: %s", body)
	}
}

func TestTaskGet_MissingRecord(t *testing.T) {
	resetTaskTestState(t)

	tmp := t.TempDir()
	taskStoreDir = tmp

	var out bytes.Buffer
	taskGetCmd.SetOut(&out)
	taskGetCmd.SetErr(&out)

	err := runTaskGet(taskGetCmd, []string{"missing"})
	if err == nil {
		t.Fatal("expected error for missing record")
	}
	e, ok := errs.AsDfseoError(err)
	if !ok {
		t.Fatalf("expected *errs.Error, got %T (%v)", err, err)
	}
	if e.Kind != errs.KindFS {
		t.Fatalf("expected KindFS, got %v", e.Kind)
	}
	if errs.ExitCode(err) != int(errs.KindFS) {
		t.Fatalf("expected exit %d, got %d", errs.KindFS, errs.ExitCode(err))
	}
}

// ----- task list ------------------------------------------------------------

func TestTaskList_NewestFirst(t *testing.T) {
	resetTaskTestState(t)

	tmp := t.TempDir()
	taskStoreDir = tmp

	store, err := tasks.NewStore(tmp)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	now := time.Now().UTC()
	if err := store.Put(tasks.Record{ID: "old", Endpoint: testTaskRecordEndpoint, SubmittedAt: now.Add(-2 * time.Hour)}); err != nil {
		t.Fatalf("Put old: %v", err)
	}
	if err := store.Put(tasks.Record{ID: "new", Endpoint: testTaskRecordEndpoint, SubmittedAt: now}); err != nil {
		t.Fatalf("Put new: %v", err)
	}

	cli.Active.Format = "table"

	var out bytes.Buffer
	taskListCmd.SetOut(&out)
	taskListCmd.SetErr(&out)

	if err := runTaskList(taskListCmd, nil); err != nil {
		t.Fatalf("runTaskList: %v", err)
	}
	body := out.String()
	if !strings.Contains(body, "ID") || !strings.Contains(body, "ENDPOINT") {
		t.Fatalf("expected header row, got: %s", body)
	}
	newPos := strings.Index(body, "new")
	oldPos := strings.Index(body, "old")
	if newPos < 0 || oldPos < 0 {
		t.Fatalf("expected both ids, got: %s", body)
	}
	if newPos > oldPos {
		t.Fatalf("expected DESC order (new before old), got:\n%s", body)
	}
}

func TestTaskList_Empty(t *testing.T) {
	resetTaskTestState(t)
	taskStoreDir = t.TempDir()

	var out, errBuf bytes.Buffer
	taskListCmd.SetOut(&out)
	taskListCmd.SetErr(&errBuf)

	if err := runTaskList(taskListCmd, nil); err != nil {
		t.Fatalf("runTaskList: %v", err)
	}
	if !strings.Contains(errBuf.String(), "(no persisted tasks)") {
		t.Fatalf("expected empty hint on stderr, got: %q / %q", errBuf.String(), out.String())
	}
}

// ----- task delete ----------------------------------------------------------

func TestTaskDelete_RemovesAndExplains(t *testing.T) {
	resetTaskTestState(t)

	tmp := t.TempDir()
	taskStoreDir = tmp
	seedTaskRecord(t, tmp, "doomed", testTaskRecordEndpoint)

	var out, errBuf bytes.Buffer
	taskDeleteCmd.SetOut(&out)
	taskDeleteCmd.SetErr(&errBuf)

	if err := runTaskDelete(taskDeleteCmd, []string{"doomed"}); err != nil {
		t.Fatalf("runTaskDelete: %v", err)
	}
	msg := errBuf.String()
	if !strings.Contains(msg, "doomed") {
		t.Fatalf("expected id in stderr, got: %q", msg)
	}
	if !strings.Contains(msg, "the task on DataForSEO is unaffected") {
		t.Fatalf("expected FR-026 wording in stderr, got: %q", msg)
	}

	// And the file is gone.
	store, _ := tasks.NewStore(tmp)
	if _, err := store.Get("doomed"); err == nil {
		t.Fatal("expected record to be deleted, but Get succeeded")
	}
}

// ----- task wait ------------------------------------------------------------

func TestTaskWait_PollsUntilReady(t *testing.T) {
	resetTaskTestState(t)

	tmp := t.TempDir()
	taskStoreDir = tmp
	seedTaskRecord(t, tmp, "task-w", testTaskRecordEndpoint)

	var hits atomic.Int64
	_, factory := newFakeTaskServer(t, func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		if n < 3 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status_code":    20100,
				"status_message": "Task In Queue.",
				"tasks":          []any{map[string]any{"status_code": 20100}},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status_code":    20000,
			"status_message": "Ok.",
			"tasks": []any{map[string]any{
				"id":          "task-w",
				"status_code": 20000,
				"result": []any{map[string]any{
					"keyword": "served",
				}},
			}},
		})
	})
	taskClientFactory = factory

	// Fast schedule so the test runs in milliseconds, not seconds.
	taskPollOpts = &tasks.PollOptions{
		Schedule: []time.Duration{1 * time.Millisecond, 2 * time.Millisecond},
	}

	var out bytes.Buffer
	taskWaitCmd.SetOut(&out)
	taskWaitCmd.SetErr(&out)
	taskWaitCmd.SetContext(context.Background())

	if err := runTaskWait(taskWaitCmd, []string{"task-w"}); err != nil {
		t.Fatalf("runTaskWait: %v", err)
	}
	if !strings.Contains(out.String(), "served") {
		t.Fatalf("expected ready payload, got: %s", out.String())
	}
	if got := hits.Load(); got != 3 {
		t.Fatalf("expected 3 fetches (2 in_progress + 1 ready), got %d", got)
	}
}

func TestTaskWait_CtrlCPrintsResumeHint(t *testing.T) {
	resetTaskTestState(t)

	tmp := t.TempDir()
	taskStoreDir = tmp
	seedTaskRecord(t, tmp, "task-cancel", testTaskRecordEndpoint)

	// Always-in-progress server so Poll never resolves on its own.
	_, factory := newFakeTaskServer(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status_code":    20100,
			"status_message": "Task In Queue.",
			"tasks":          []any{map[string]any{"status_code": 20100}},
		})
	})
	taskClientFactory = factory

	// Sleeper that cancels its own context after the first call so Poll's
	// next ctx.Err() check returns context.Canceled — same observable shape
	// as the real signal.NotifyContext path.
	taskPollOpts = &tasks.PollOptions{
		Schedule: []time.Duration{1 * time.Millisecond},
		Sleep: func(ctx context.Context, d time.Duration) error {
			// Simulate Ctrl-C arriving during the inter-poll sleep. We don't
			// have the cancel func here, so instead we return Canceled
			// directly — Poll treats that as ctx.Err() and exits the loop.
			return context.Canceled
		},
	}

	var out, errBuf bytes.Buffer
	taskWaitCmd.SetOut(&out)
	taskWaitCmd.SetErr(&errBuf)
	taskWaitCmd.SetContext(context.Background())

	err := runTaskWait(taskWaitCmd, []string{"task-cancel"})
	if err == nil {
		t.Fatal("expected interruptError, got nil")
	}
	var ie *interruptError
	if !errors.As(err, &ie) {
		t.Fatalf("expected *interruptError, got %T (%v)", err, err)
	}
	if got := ie.ExitCode(); got != taskWaitInterruptCode {
		t.Fatalf("expected exit %d, got %d", taskWaitInterruptCode, got)
	}
	hint := errBuf.String()
	if !strings.Contains(hint, "task-cancel") {
		t.Fatalf("hint missing id, got: %q", hint)
	}
	if !strings.Contains(hint, "dfseo task get task-cancel") {
		t.Fatalf("hint missing resume command, got: %q", hint)
	}
	// Record path on disk.
	store, _ := tasks.NewStore(tmp)
	if !strings.Contains(hint, store.Path("task-cancel")) {
		t.Fatalf("hint missing record path, got: %q", hint)
	}
}
