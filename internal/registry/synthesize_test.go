package registry

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KLIXPERT-io/dataforseo-cli/internal/auth"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/cli"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/config"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/errs"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/httpclient"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/logs"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/tasks"
	"github.com/spf13/cobra"
)

// TestInstall_BuildsTree feeds a minimal registry with one entry nested under
// `serp google organic live` and asserts every intermediate cobra node exists.
func TestInstall_BuildsTree(t *testing.T) {
	reg := &Registry{
		Entries: []Entry{
			{
				Category:    "serp",
				Subcommand:  []string{"google", "organic", "live"},
				Path:        "serp/google/organic/live/regular",
				Method:      "POST",
				Mode:        "live",
				Description: "Google organic SERP",
				CreditCost:  "$0.002 per call",
				Example:     "dfseo serp google organic live --keyword pizza",
				HelpText:    "Runs Google organic SERP live.",
				ResponseSample: `{
  "items": [],
  "total_count": 0
}`,
				Flags: []Flag{
					{Name: "keyword", Short: "k", Type: "string", Required: true, Help: "kw"},
				},
			},
		},
	}

	root := &cobra.Command{Use: "dfseo"}
	if err := Install(root, reg, Deps{Cfg: config.Default(), Globals: cli.Active}); err != nil {
		t.Fatalf("Install: %v", err)
	}

	leaf := findCommand(t, root, []string{"serp", "google", "organic", "live"})
	if leaf.Short != "Google organic SERP" {
		t.Errorf("Short mismatch: %q", leaf.Short)
	}

	// Long help must carry the FR-032 contract bullets.
	long := leaf.Long
	for _, want := range []string{
		"Mode: LIVE",
		"Credit cost: $0.002 per call",
		"Example:",
		"Response sample:",
		"-------------------",
		"total_count",
	} {
		if !strings.Contains(long, want) {
			t.Errorf("Long missing %q\n---\n%s\n---", want, long)
		}
	}

	// Required flag must be marked as such on the cobra command.
	if kw := leaf.Flags().Lookup("keyword"); kw == nil {
		t.Fatal("keyword flag not registered")
	}
	reqs := leaf.Flags().Lookup("keyword").Annotations["cobra_annotation_bash_completion_one_required_flag"]
	if len(reqs) == 0 || reqs[0] != "true" {
		t.Error("keyword flag should be required")
	}

	// Live-mode commands must NOT carry a --wait flag (that's task-mode only).
	if leaf.Flags().Lookup("wait") != nil {
		t.Error("live-mode leaf should not bind --wait")
	}
}

// TestBuildLongHelp_NoSample confirms the "(no sample available yet)" fallback
// from FR-032 when both ResponseSample and ResponseSampleRef are empty.
func TestBuildLongHelp_NoSample(t *testing.T) {
	out := buildLongHelp(Entry{
		Mode:       "live",
		CreditCost: "",
	})
	if !strings.Contains(out, "(no sample available yet)") {
		t.Errorf("missing sample fallback:\n%s", out)
	}
	if !strings.Contains(out, "Mode: LIVE") {
		t.Errorf("missing mode badge:\n%s", out)
	}
	if !strings.Contains(out, "Credit cost: unknown") {
		t.Errorf("missing credit fallback:\n%s", out)
	}
}

// TestInstall_SharedIntermediateNodes ensures two entries nested under the
// same category+subcommand chain reuse the same cobra parent (rather than
// creating duplicate siblings, which would cause cobra to panic on Execute).
func TestInstall_SharedIntermediateNodes(t *testing.T) {
	reg := &Registry{Entries: []Entry{
		{
			Category: "serp", Subcommand: []string{"google", "a"},
			Path: "p/a", Method: "POST", Mode: "live", Description: "A",
		},
		{
			Category: "serp", Subcommand: []string{"google", "b"},
			Path: "p/b", Method: "POST", Mode: "live", Description: "B",
		},
	}}
	root := &cobra.Command{Use: "dfseo"}
	if err := Install(root, reg, Deps{Cfg: config.Default(), Globals: cli.Active}); err != nil {
		t.Fatalf("Install: %v", err)
	}
	// Both should land under the SAME google node.
	google := findCommand(t, root, []string{"serp", "google"})
	names := map[string]bool{}
	for _, c := range google.Commands() {
		names[c.Use] = true
	}
	if !names["a"] || !names["b"] {
		t.Fatalf("want both a and b under serp/google, got %v", names)
	}
}

// TestInstall_TaskMode_BindsWaitFlag verifies that task-mode entries get a
// per-command --wait flag (FR-027) while live-mode entries don't.
func TestInstall_TaskMode_BindsWaitFlag(t *testing.T) {
	reg := &Registry{Entries: []Entry{{
		Category: "serp", Subcommand: []string{"organic", "task-post"},
		Path: "serp/google/organic/task_post", Method: "POST", Mode: "task",
		TaskGetPath: "serp/google/organic/task_get/advanced",
		Description: "submit",
	}}}
	root := &cobra.Command{Use: "dfseo"}
	if err := Install(root, reg, Deps{Cfg: config.Default(), Globals: cli.Active}); err != nil {
		t.Fatalf("Install: %v", err)
	}
	leaf := findCommand(t, root, []string{"serp", "organic", "task-post"})
	if leaf.Flags().Lookup("wait") == nil {
		t.Error("task-mode leaf must bind --wait")
	}
}

// taskFixture wires an httptest server, an injected tasks store, and a leaf
// task-mode command pointed at both. The handler routes on URL.Path so a
// single server can answer both task_post and task_get.
type taskFixture struct {
	srv          *httptest.Server
	taskStore    *tasks.Store
	root         *cobra.Command
	leaf         *cobra.Command
	postHits     *atomic.Int64
	getHits      *atomic.Int64
	lastPostBody []byte
}

// newTaskFixture configures one task-mode entry and returns the leaf cmd
// ready for RunE plus counters and the persistence store.
//
// postRespFn / getRespFn let each test author the responses for the
// submission and the (possibly multi-call) polling loop respectively.
func newTaskFixture(
	t *testing.T,
	entry Entry,
	postRespFn func() any,
	getRespFn func(callIdx int64) any,
) *taskFixture {
	t.Helper()

	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", tmp)
	t.Setenv(auth.EnvLogin, "testlogin")
	t.Setenv(auth.EnvPassword, "testpass")

	postHits := &atomic.Int64{}
	getHits := &atomic.Int64{}
	fx := &taskFixture{postHits: postHits, getHits: getHits}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "task_post"):
			postHits.Add(1)
			body := make([]byte, r.ContentLength)
			if r.ContentLength > 0 {
				_, _ = r.Body.Read(body)
				fx.lastPostBody = body
			}
			_ = json.NewEncoder(w).Encode(postRespFn())
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "task_get"):
			idx := getHits.Add(1) - 1
			_ = json.NewEncoder(w).Encode(getRespFn(idx))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	fx.srv = srv

	store, err := tasks.NewStore(filepath.Join(tmp, "tasks"))
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	fx.taskStore = store

	factory := func(_ httpclient.Env, creds httpclient.Credentials, _ string, _ logs.Writer) (*httpclient.Client, error) {
		return httpclient.New(httpclient.Options{BaseURL: srv.URL, Creds: creds})
	}

	// Reset cli.Active so the previous test's --format/--filter doesn't leak
	// into pipeline output here.
	*cli.Active = cli.Globals{Format: "json"}

	deps := Deps{
		Cfg:       config.Default(),
		Globals:   cli.Active,
		NewClient: factory,
		Tasks:     store,
		PollOpts: &tasks.PollOptions{
			// Millisecond schedule keeps these tests fast even when the
			// loop has to retry several times.
			Schedule: []time.Duration{time.Millisecond},
		},
		Now: func() time.Time { return time.Date(2026, 4, 25, 12, 0, 0, 0, time.UTC) },
	}

	reg := &Registry{Entries: []Entry{entry}}
	root := &cobra.Command{Use: "dfseo"}
	if err := Install(root, reg, deps); err != nil {
		t.Fatalf("Install: %v", err)
	}
	fx.root = root

	segs := append([]string{entry.Category}, entry.Subcommand...)
	fx.leaf = findCommand(t, root, segs)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	fx.leaf.SetContext(ctx)
	return fx
}

// TestInstall_TaskMode_SubmitWithoutWait covers the FR-025 fire-and-forget
// path: one POST hit, an id printed on stderr, the record persisted on disk.
func TestInstall_TaskMode_SubmitWithoutWait(t *testing.T) {
	entry := Entry{
		Category:    "serp",
		Subcommand:  []string{"organic", "task-post"},
		Path:        "serp/google/organic/task_post",
		TaskGetPath: "serp/google/organic/task_get/advanced",
		Method:      "POST",
		Mode:        "task",
		Description: "submit task",
		Flags: []Flag{
			{Name: "keyword", Type: "string", Required: true},
		},
	}
	taskID := "01010101-0000-0000-0000-deadbeef"

	postResp := func() any {
		return map[string]any{
			"status_code": 20000,
			"tasks": []any{map[string]any{
				"id":          taskID,
				"status_code": 20100,
				"result":      nil,
			}},
		}
	}
	getResp := func(int64) any {
		t.Errorf("task_get must not be called without --wait")
		return nil
	}

	fx := newTaskFixture(t, entry, postResp, getResp)
	if err := fx.leaf.Flags().Set("keyword", "pizza"); err != nil {
		t.Fatalf("set keyword: %v", err)
	}

	var stdout, stderr bytes.Buffer
	fx.leaf.SetOut(&stdout)
	fx.leaf.SetErr(&stderr)

	if err := fx.leaf.RunE(fx.leaf, nil); err != nil {
		t.Fatalf("RunE: %v", err)
	}

	if got := fx.postHits.Load(); got != 1 {
		t.Errorf("expected 1 task_post hit, got %d", got)
	}
	if got := fx.getHits.Load(); got != 0 {
		t.Errorf("expected 0 task_get hits without --wait, got %d", got)
	}

	// stderr should advertise the id and the on-disk record path.
	errOut := stderr.String()
	if !strings.Contains(errOut, taskID) {
		t.Errorf("stderr missing task id %q:\n%s", taskID, errOut)
	}
	if !strings.Contains(errOut, fx.taskStore.Path(taskID)) {
		t.Errorf("stderr missing record path %q:\n%s", fx.taskStore.Path(taskID), errOut)
	}

	// stdout must NOT carry pipeline output for the fire-and-forget path —
	// scripts piping submit | jq would choke on stray JSON.
	if got := strings.TrimSpace(stdout.String()); got != "" {
		t.Errorf("stdout should be empty without --wait, got: %q", got)
	}

	// Record must exist on disk with TaskGetPath stamped on it so resume
	// commands can find the task_get URL without consulting the registry.
	rec, err := fx.taskStore.Get(taskID)
	if err != nil {
		t.Fatalf("store.Get: %v", err)
	}
	if rec.Endpoint != entry.Path {
		t.Errorf("record.Endpoint = %q, want %q", rec.Endpoint, entry.Path)
	}
	if rec.TaskGetPath != entry.TaskGetPath {
		t.Errorf("record.TaskGetPath = %q, want %q", rec.TaskGetPath, entry.TaskGetPath)
	}
	if rec.Body["keyword"] != "pizza" {
		t.Errorf("record.Body.keyword = %v, want pizza", rec.Body["keyword"])
	}
}

// TestInstall_TaskMode_SubmitAndWait exercises the FR-027 polling path:
// task_post returns an id, the first task_get returns 20100 (in queue), the
// second returns 20000 (Ok), and the final envelope is run through the
// pipeline so --format=json strips the envelope down to result[].
func TestInstall_TaskMode_SubmitAndWait(t *testing.T) {
	entry := Entry{
		Category:    "serp",
		Subcommand:  []string{"organic", "task-post"},
		Path:        "serp/google/organic/task_post",
		TaskGetPath: "serp/google/organic/task_get/advanced",
		Method:      "POST",
		Mode:        "task",
		Description: "submit task",
		Flags: []Flag{
			{Name: "keyword", Type: "string", Required: true},
		},
	}
	taskID := "01010101-0000-0000-0000-cafef00d"

	postResp := func() any {
		return map[string]any{
			"status_code": 20000,
			"tasks": []any{map[string]any{
				"id":          taskID,
				"status_code": 20100,
			}},
		}
	}
	getResp := func(idx int64) any {
		// First two calls: still in queue. Third: Ok with a real result.
		if idx < 2 {
			return map[string]any{
				"status_code": 20000,
				"tasks": []any{map[string]any{
					"id":          taskID,
					"status_code": 20100,
				}},
			}
		}
		return map[string]any{
			"status_code": 20000,
			"tasks": []any{map[string]any{
				"id":          taskID,
				"status_code": 20000,
				"result": []any{map[string]any{
					"items": []any{
						map[string]any{"title": "t1", "url": "u1"},
						map[string]any{"title": "t2", "url": "u2"},
					},
				}},
			}},
		}
	}

	fx := newTaskFixture(t, entry, postResp, getResp)
	if err := fx.leaf.Flags().Set("keyword", "pizza"); err != nil {
		t.Fatalf("set keyword: %v", err)
	}
	if err := fx.leaf.Flags().Set("wait", "true"); err != nil {
		t.Fatalf("set wait: %v", err)
	}

	var stdout bytes.Buffer
	fx.leaf.SetOut(&stdout)

	if err := fx.leaf.RunE(fx.leaf, nil); err != nil {
		t.Fatalf("RunE: %v", err)
	}

	if got := fx.postHits.Load(); got != 1 {
		t.Errorf("expected 1 task_post hit, got %d", got)
	}
	if got := fx.getHits.Load(); got != 3 {
		t.Errorf("expected 3 task_get polls, got %d", got)
	}

	// Final stdout must be the pipeline-formatted result. With --format=json
	// and the default envelope strip we expect a list of items containing
	// title/url.
	out := stdout.String()
	if !strings.Contains(out, `"title"`) || !strings.Contains(out, `"u1"`) {
		t.Errorf("pipeline output missing result fields:\n%s", out)
	}
	// Envelope keys must have been stripped.
	if strings.Contains(out, `"status_code"`) || strings.Contains(out, `"tasks"`) {
		t.Errorf("envelope should be stripped from --wait output:\n%s", out)
	}
}

// TestInstall_TaskMode_WaitTreatsHandlerLimitAsInQueue is the regression for
// the bug where --wait bailed at exit 3 the moment task_get returned 40601 or
// 40602. DataForSEO emits these "Task Handler Limit Exceed" codes (often with
// status_message "Task In Queue.") during normal queueing, so they must be
// polled through, not surfaced as terminal errors. Matches cmd/dfseo/task.go's
// inProgressCodes.
func TestInstall_TaskMode_WaitTreatsHandlerLimitAsInQueue(t *testing.T) {
	entry := Entry{
		Category:    "serp",
		Subcommand:  []string{"organic", "task-post"},
		Path:        "serp/google/organic/task_post",
		TaskGetPath: "serp/google/organic/task_get/advanced",
		Method:      "POST",
		Mode:        "task",
		Description: "submit task",
		Flags: []Flag{
			{Name: "keyword", Type: "string", Required: true},
		},
	}
	taskID := "01010101-0000-0000-0000-40602bad"

	postResp := func() any {
		return map[string]any{
			"status_code": 20000,
			"tasks": []any{map[string]any{
				"id":          taskID,
				"status_code": 20100,
			}},
		}
	}
	// Sequence: 40602 → 40601 → 20000. Both transient codes must be polled
	// through; only the 20000 ends the loop.
	getResp := func(idx int64) any {
		switch idx {
		case 0:
			return map[string]any{
				"status_code": 20000,
				"tasks": []any{map[string]any{
					"id":             taskID,
					"status_code":    40602,
					"status_message": "Task In Queue.",
				}},
			}
		case 1:
			return map[string]any{
				"status_code": 20000,
				"tasks": []any{map[string]any{
					"id":             taskID,
					"status_code":    40601,
					"status_message": "Task Handler Limit Exceed.",
				}},
			}
		default:
			return map[string]any{
				"status_code": 20000,
				"tasks": []any{map[string]any{
					"id":          taskID,
					"status_code": 20000,
					"result": []any{map[string]any{
						"items": []any{map[string]any{"title": "t1", "url": "u1"}},
					}},
				}},
			}
		}
	}

	fx := newTaskFixture(t, entry, postResp, getResp)
	if err := fx.leaf.Flags().Set("keyword", "pizza"); err != nil {
		t.Fatalf("set keyword: %v", err)
	}
	if err := fx.leaf.Flags().Set("wait", "true"); err != nil {
		t.Fatalf("set wait: %v", err)
	}

	var stdout bytes.Buffer
	fx.leaf.SetOut(&stdout)

	if err := fx.leaf.RunE(fx.leaf, nil); err != nil {
		t.Fatalf("RunE: %v (--wait should poll through 40601/40602)", err)
	}

	if got := fx.getHits.Load(); got != 3 {
		t.Errorf("expected 3 task_get polls (40602 → 40601 → 20000), got %d", got)
	}
	out := stdout.String()
	if !strings.Contains(out, `"title"`) || !strings.Contains(out, `"u1"`) {
		t.Errorf("pipeline output missing result fields:\n%s", out)
	}
}

// TestInstall_TaskMode_PostError surfaces a structured error when task_post
// returns a non-2xx — exit code must round-trip to KindAPI (3) so scripts
// can distinguish API failures from network blips.
func TestInstall_TaskMode_PostError(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", tmp)
	t.Setenv(auth.EnvLogin, "testlogin")
	t.Setenv(auth.EnvPassword, "testpass")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status_code":    40000,
			"status_message": "Bad Request.",
		})
	}))
	t.Cleanup(srv.Close)

	store, err := tasks.NewStore(filepath.Join(tmp, "tasks"))
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}

	factory := func(_ httpclient.Env, creds httpclient.Credentials, _ string, _ logs.Writer) (*httpclient.Client, error) {
		// MaxRetries=1 so 4xx fails fast; default retries would still bail
		// because 4xx isn't retryable, but explicit is friendlier.
		return httpclient.New(httpclient.Options{BaseURL: srv.URL, Creds: creds, MaxRetries: 1})
	}

	*cli.Active = cli.Globals{Format: "json"}

	entry := Entry{
		Category: "serp", Subcommand: []string{"organic", "task-post"},
		Path: "serp/google/organic/task_post", Method: "POST", Mode: "task",
		TaskGetPath: "serp/google/organic/task_get/advanced",
		Description: "submit task",
		Flags:       []Flag{{Name: "keyword", Type: "string", Required: true}},
	}
	deps := Deps{
		Cfg: config.Default(), Globals: cli.Active, NewClient: factory,
		Tasks:    store,
		PollOpts: &tasks.PollOptions{Schedule: []time.Duration{time.Millisecond}},
	}
	reg := &Registry{Entries: []Entry{entry}}
	root := &cobra.Command{Use: "dfseo"}
	if err := Install(root, reg, deps); err != nil {
		t.Fatalf("Install: %v", err)
	}
	leaf := findCommand(t, root, []string{"serp", "organic", "task-post"})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	leaf.SetContext(ctx)
	_ = leaf.Flags().Set("keyword", "pizza")

	err = leaf.RunE(leaf, nil)
	if err == nil {
		t.Fatal("want error from 4xx task_post")
	}
	e, ok := errs.AsDfseoError(err)
	if !ok {
		t.Fatalf("want *errs.Error, got %T: %v", err, err)
	}
	if e.Kind != errs.KindAPI {
		t.Errorf("want KindAPI, got %v", e.Kind)
	}
}

// TestInstall_TaskMode_TerminalPollError ensures a poll cycle aborts (rather
// than spinning forever) when task_get returns a non-recoverable status_code.
func TestInstall_TaskMode_TerminalPollError(t *testing.T) {
	entry := Entry{
		Category: "serp", Subcommand: []string{"organic", "task-post"},
		Path: "serp/google/organic/task_post", Method: "POST", Mode: "task",
		TaskGetPath: "serp/google/organic/task_get/advanced",
		Description: "submit task",
		Flags:       []Flag{{Name: "keyword", Type: "string", Required: true}},
	}
	taskID := "01010101-0000-0000-0000-baadc0de"

	postResp := func() any {
		return map[string]any{
			"status_code": 20000,
			"tasks":       []any{map[string]any{"id": taskID, "status_code": 20100}},
		}
	}
	getResp := func(int64) any {
		// 40400 → terminal task-level failure (not in the 20xxx OK family).
		return map[string]any{
			"status_code": 20000,
			"tasks": []any{map[string]any{
				"id":             taskID,
				"status_code":    40400,
				"status_message": "Task Not Found.",
			}},
		}
	}

	fx := newTaskFixture(t, entry, postResp, getResp)
	_ = fx.leaf.Flags().Set("keyword", "pizza")
	_ = fx.leaf.Flags().Set("wait", "true")

	var stdout bytes.Buffer
	fx.leaf.SetOut(&stdout)
	err := fx.leaf.RunE(fx.leaf, nil)
	if err == nil {
		t.Fatal("expected terminal poll error")
	}
	e, ok := errs.AsDfseoError(err)
	if !ok {
		t.Fatalf("want *errs.Error, got %T", err)
	}
	if e.Kind != errs.KindAPI {
		t.Errorf("want KindAPI, got %v", e.Kind)
	}
	if got := fx.getHits.Load(); got != 1 {
		t.Errorf("expected single poll before bailing, got %d", got)
	}
}

// TestInstall_PathParam_BindsFlag verifies bindPathParamFlags exposes a
// cobra string flag for each declared PathParam, and that an optional
// path-param is NOT marked required.
func TestInstall_PathParam_BindsFlag(t *testing.T) {
	reg := &Registry{Entries: []Entry{{
		Category:    "serp",
		Subcommand:  []string{"google", "locations"},
		Path:        "serp/google/locations/{country}",
		Method:      "GET",
		Mode:        "live",
		Description: "list locations",
		PathParams: []PathParam{
			{Name: "country", Required: false, Help: "ISO code"},
		},
	}}}
	root := &cobra.Command{Use: "dfseo"}
	if err := Install(root, reg, Deps{Cfg: config.Default(), Globals: cli.Active}); err != nil {
		t.Fatalf("Install: %v", err)
	}
	leaf := findCommand(t, root, []string{"serp", "google", "locations"})
	flag := leaf.Flags().Lookup("country")
	if flag == nil {
		t.Fatal("country flag not registered")
	}
	if flag.Usage != "ISO code" {
		t.Errorf("flag usage = %q, want %q", flag.Usage, "ISO code")
	}
	reqs := flag.Annotations["cobra_annotation_bash_completion_one_required_flag"]
	if len(reqs) > 0 && reqs[0] == "true" {
		t.Error("optional path-param should NOT be marked required")
	}
}

// TestInstall_PathParam_SubstitutesURL exercises the full RunE pathway:
// a GET entry with one optional path-param, hit twice (once with --country
// set, once without). The fake server records the URL.Path it received so
// the test can assert substitution + trailing-segment strip.
func TestInstall_PathParam_SubstitutesURL(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", tmp)
	t.Setenv(auth.EnvLogin, "testlogin")
	t.Setenv(auth.EnvPassword, "testpass")

	var seenPaths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenPaths = append(seenPaths, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status_code": 20000,
			"tasks":       []any{map[string]any{"id": "x"}},
		})
	}))
	t.Cleanup(srv.Close)

	factory := func(_ httpclient.Env, creds httpclient.Credentials, _ string, _ logs.Writer) (*httpclient.Client, error) {
		return httpclient.New(httpclient.Options{BaseURL: srv.URL, Creds: creds})
	}
	*cli.Active = cli.Globals{Format: "json", NoCache: true}

	entry := Entry{
		Category:    "serp",
		Subcommand:  []string{"google", "locations"},
		Path:        "serp/google/locations/{country}",
		Method:      "GET",
		Mode:        "live",
		Description: "list locations",
		PathParams:  []PathParam{{Name: "country", Required: false, Help: "ISO"}},
	}
	deps := Deps{Cfg: config.Default(), Globals: cli.Active, NewClient: factory}

	// --- Call 1: --country at -> /v3/serp/google/locations/at ---
	{
		root := &cobra.Command{Use: "dfseo"}
		if err := Install(root, &Registry{Entries: []Entry{entry}}, deps); err != nil {
			t.Fatalf("Install: %v", err)
		}
		leaf := findCommand(t, root, []string{"serp", "google", "locations"})
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		t.Cleanup(cancel)
		leaf.SetContext(ctx)
		var stdout bytes.Buffer
		leaf.SetOut(&stdout)
		_ = leaf.Flags().Set("country", "at")
		if err := leaf.RunE(leaf, nil); err != nil {
			t.Fatalf("RunE with --country: %v", err)
		}
	}

	// --- Call 2: no --country -> /v3/serp/google/locations (trailing strip) ---
	{
		root := &cobra.Command{Use: "dfseo"}
		if err := Install(root, &Registry{Entries: []Entry{entry}}, deps); err != nil {
			t.Fatalf("Install: %v", err)
		}
		leaf := findCommand(t, root, []string{"serp", "google", "locations"})
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		t.Cleanup(cancel)
		leaf.SetContext(ctx)
		var stdout bytes.Buffer
		leaf.SetOut(&stdout)
		if err := leaf.RunE(leaf, nil); err != nil {
			t.Fatalf("RunE without --country: %v", err)
		}
	}

	if len(seenPaths) != 2 {
		t.Fatalf("expected 2 server hits, got %d (paths=%v)", len(seenPaths), seenPaths)
	}
	// httptest.Server has no /v3/ base; the path reflects substitution alone.
	if seenPaths[0] != "/serp/google/locations/at" {
		t.Errorf("call 1 path = %q, want /serp/google/locations/at", seenPaths[0])
	}
	if seenPaths[1] != "/serp/google/locations" {
		t.Errorf("call 2 path (optional unset) = %q, want /serp/google/locations", seenPaths[1])
	}
}

// TestInstall_PathParam_RequiredMissing verifies cobra's required-flag
// machinery is wired for path-params: leaving a Required path-param unset
// must produce a usage error (not ship a literal "{name}" to the API).
func TestInstall_PathParam_RequiredMissing(t *testing.T) {
	reg := &Registry{Entries: []Entry{{
		Category:    "x",
		Subcommand:  []string{"y"},
		Path:        "x/y/{must}",
		Method:      "GET",
		Mode:        "live",
		Description: "x",
		PathParams:  []PathParam{{Name: "must", Required: true, Help: "must"}},
	}}}
	root := &cobra.Command{Use: "dfseo"}
	if err := Install(root, reg, Deps{Cfg: config.Default(), Globals: cli.Active}); err != nil {
		t.Fatalf("Install: %v", err)
	}
	leaf := findCommand(t, root, []string{"x", "y"})
	flag := leaf.Flags().Lookup("must")
	if flag == nil {
		t.Fatal("must flag not registered")
	}
	reqs := flag.Annotations["cobra_annotation_bash_completion_one_required_flag"]
	if len(reqs) == 0 || reqs[0] != "true" {
		t.Error("required path-param flag should be marked required")
	}
}

// TestSubstitutePath_NoParams covers the no-op path: an entry without any
// PathParams returns the registered Path verbatim.
func TestSubstitutePath_NoParams(t *testing.T) {
	cmd := &cobra.Command{}
	got, _, err := substitutePath(cmd, Entry{Path: "serp/google/organic/live/regular"})
	if err != nil {
		t.Fatalf("substitutePath: %v", err)
	}
	if got != "serp/google/organic/live/regular" {
		t.Errorf("got %q, want unchanged path", got)
	}
}

// findCommand navigates a cobra tree step by step and fails the test if any
// segment is missing.
func findCommand(t *testing.T, root *cobra.Command, path []string) *cobra.Command {
	t.Helper()
	cur := root
	for _, seg := range path {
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
