package registry

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/KLIXPERT-io/dataforseo-cli/internal/auth"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/errs"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/httpclient"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/logs"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/tasks"
	"github.com/spf13/cobra"
)

// DataForSEO uses 5-digit codes inside the task envelope (distinct from HTTP
// status). The codes we care about for polling readiness:
//
//	20000 — Ok (task completed; result is populated)
//	20100 — Task Created/In Queue (still pending)
//	40601 — Task Handler Limit Exceed (transient: keep polling)
//	40602 — Task Handler Limit Exceed (transient: keep polling; the API also
//	        sometimes returns this code with status_message "Task In Queue.")
//
// Anything else is treated as a terminal failure and surfaced as a structured
// API error.
const (
	taskStatusOK      = 20000
	taskStatusInQueue = 20100
)

// taskInProgressCodes mirrors cmd/dfseo/task.go's inProgressCodes — both
// encode the same upstream behavior. Kept duplicated rather than imported to
// avoid an internal-package cycle (cmd/dfseo already imports registry).
var taskInProgressCodes = map[int]bool{
	taskStatusInQueue: true,
	40601:             true,
	40602:             true,
}

// runTaskMode is the FR-025 / FR-027 dispatcher: submit (always) and, when
// --wait is set, poll <task_get_path>/<id> until ready, then run the final
// envelope through the normal output pipeline so --format / --filter / --raw
// behave identically to live-mode.
//
// Cache: task-mode endpoints intentionally bypass the cache. Submissions are
// unique per call and task_get state changes by definition.
func runTaskMode(cmd *cobra.Command, entry Entry, deps Deps) error {
	// Resolve env + creds (shared with live-mode path; same precedence rules).
	env, err := httpclient.ResolveEnv(deps.Cfg, deps.Globals.Sandbox, deps.Globals.Live)
	if err != nil {
		return err
	}
	creds, src, err := auth.Load(deps.Cfg)
	if err != nil {
		return err
	}
	if src == auth.SourceNone {
		return errs.NewAuth(0, "no credentials — run 'dfseo init'")
	}

	// Compose the outbound body the same way live-mode does. task_post
	// endpoints are always POST per DataForSEO conventions; if a registry
	// author somehow gets here with method=GET we fail loudly.
	if strings.ToUpper(entry.Method) != "POST" {
		return errs.NewUsage(fmt.Sprintf(
			"task-mode entry %q has method %q (only POST is supported for task_post)",
			entry.Path, entry.Method))
	}
	body, _, ferr := composeRequest(cmd, entry)
	if ferr != nil {
		return ferr
	}

	// Build the HTTP client and pull the request context (cobra wires one in
	// via SetContext; tests use t.Context-ish or a manual WithTimeout).
	client, err := deps.NewClient(env, creds, commandPath(cmd), deps.logger())
	if err != nil {
		return err
	}
	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	if deps.Globals.LogOff {
		ctx = logs.WithDisabled(ctx)
	}
	// Task-mode deliberately bypasses the cache (submission is unique
	// per call, task_get state changes by definition). Tag every
	// outbound request so the emitted Entry reflects this honestly.
	ctx = httpclient.WithCacheState(ctx, logs.CacheBypass)

	// 1. Submit. DataForSEO expects a one-element batch at the root.
	rawSubmit, _, err := client.Post(ctx, entry.Path, []any{body})
	if err != nil {
		return err
	}

	// 2. Parse the task id out of tasks[0].id.
	taskID, perr := parseSubmittedTaskID(rawSubmit, entry.Path)
	if perr != nil {
		return perr
	}

	// 3. Persist the Record so resume commands can find this task later.
	store, terr := deps.tasksStore()
	if terr != nil {
		return terr
	}
	if store == nil {
		return errs.NewFS("tasks store not configured (cmd-layer wiring error)")
	}
	rec := tasks.Record{
		ID:          taskID,
		Endpoint:    entry.Path,
		TaskGetPath: entry.TaskGetPath,
		SubmittedAt: deps.now(),
		Body:        body,
	}
	if err := store.Put(rec); err != nil {
		return err
	}

	// 4. Read --wait. Bound to the leaf via Install when Mode == ModeTask, so
	//    Lookup must succeed for any valid task-mode command.
	wait, _ := cmd.Flags().GetBool("wait")

	if !wait {
		// Fire-and-forget: print the id + record path on stderr so scripts
		// can grep them, exit 0.
		fmt.Fprintf(cmd.ErrOrStderr(),
			"task submitted: id=%s\nrecord: %s\n",
			taskID, store.Path(taskID))
		return nil
	}

	// 5. --wait branch: poll <task_get_path>/<id> with the FR-027 backoff,
	//    surface terminal API errors, and pipe the final envelope through the
	//    normal pipeline so --format/--filter/--limit/--raw all work.
	getPath := strings.TrimRight(entry.TaskGetPath, "/") + "/" + taskID
	pollable := &taskGetPollable{client: client, path: getPath}

	finalEnvelope, err := tasks.Poll(ctx, pollable, deps.PollOpts)
	if err != nil {
		return err
	}
	_, werr := runPipelineAndWrite(cmd, finalEnvelope, entry, deps.Globals)
	return werr
}

// taskGetPollable adapts httpclient.Client + a task_get path to tasks.Pollable.
// One Fetch = one GET; readiness is decided by inspecting tasks[0].status_code.
type taskGetPollable struct {
	client *httpclient.Client
	path   string
}

// Fetch issues a single GET to the task_get endpoint and decides whether the
// task is ready. Errors from the HTTP layer are returned verbatim (already
// *errs.Error) so the caller's structured error is preserved.
func (p *taskGetPollable) Fetch(ctx context.Context) (bool, []byte, error) {
	raw, _, err := p.client.Get(ctx, p.path, nil)
	if err != nil {
		return false, nil, err
	}
	ready, perr := taskReady(raw, p.path)
	if perr != nil {
		return false, nil, perr
	}
	if !ready {
		return false, nil, nil
	}
	return true, raw, nil
}

// parseSubmittedTaskID pulls tasks[0].id out of a /task_post response. The
// envelope shape is {tasks: [{id, status_code, ...}]}; we accept both an
// in-queue (20100) and an Ok (20000) status_code at the task level here, but
// reject anything outside that range as a terminal failure.
func parseSubmittedTaskID(raw []byte, endpoint string) (string, error) {
	var env struct {
		StatusCode    int    `json:"status_code"`
		StatusMessage string `json:"status_message"`
		Tasks         []struct {
			ID            string `json:"id"`
			StatusCode    int    `json:"status_code"`
			StatusMessage string `json:"status_message"`
		} `json:"tasks"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return "", errs.NewNetwork(fmt.Sprintf(
			"task_post %s: cannot decode response: %v", endpoint, err))
	}
	if len(env.Tasks) == 0 {
		// Some upstream errors come through with an empty tasks[]; surface a
		// structured API error so exit code = 3 and the user sees the API
		// status_code.
		code := env.StatusCode
		msg := env.StatusMessage
		if msg == "" {
			msg = "task_post returned no tasks[]"
		}
		return "", errs.NewAPI(code, msg, endpoint)
	}
	t := env.Tasks[0]
	if t.ID == "" {
		msg := t.StatusMessage
		if msg == "" {
			msg = "task_post response missing tasks[0].id"
		}
		return "", errs.NewAPI(t.StatusCode, msg, endpoint)
	}
	// A task-level status outside the expected family means submission
	// itself failed even though tasks[0].id is populated. Surface the API
	// error so exit code = 3.
	if t.StatusCode != 0 && t.StatusCode != taskStatusOK && t.StatusCode != taskStatusInQueue {
		return "", errs.NewAPI(t.StatusCode, t.StatusMessage, endpoint)
	}
	return t.ID, nil
}

// taskReady inspects a task_get response and decides whether the task is done.
// Returns (true, nil) when status_code == 20000 (Ok), (false, nil) when 20100
// (in queue), and (false, *errs.Error) for any other code.
func taskReady(raw []byte, endpoint string) (bool, error) {
	var env struct {
		StatusCode    int    `json:"status_code"`
		StatusMessage string `json:"status_message"`
		Tasks         []struct {
			ID            string          `json:"id"`
			StatusCode    int             `json:"status_code"`
			StatusMessage string          `json:"status_message"`
			Result        json.RawMessage `json:"result"`
		} `json:"tasks"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return false, errs.NewNetwork(fmt.Sprintf(
			"task_get %s: cannot decode response: %v", endpoint, err))
	}
	if len(env.Tasks) == 0 {
		// Empty tasks[] with a transient envelope code = still cooking.
		if taskInProgressCodes[env.StatusCode] {
			return false, nil
		}
		msg := env.StatusMessage
		if msg == "" {
			msg = "task_get returned no tasks[]"
		}
		return false, errs.NewAPI(env.StatusCode, msg, endpoint)
	}
	t := env.Tasks[0]
	switch {
	case t.StatusCode == taskStatusOK:
		// Belt and braces: a 20000 with a null/missing result still counts
		// as ready — DataForSEO occasionally returns Ok with an empty
		// result for tasks whose underlying query yielded nothing.
		return true, nil
	case t.StatusCode == 0:
		// No task-level status_code at all: treat as in-queue rather than
		// erroring out. The next poll will most likely surface a real code.
		return false, nil
	case taskInProgressCodes[t.StatusCode]:
		return false, nil
	default:
		return false, errs.NewAPI(t.StatusCode, t.StatusMessage, endpoint)
	}
}
