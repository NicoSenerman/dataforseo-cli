package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"text/tabwriter"

	"github.com/KLIXPERT-io/dataforseo-cli/internal/auth"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/cli"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/config"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/errs"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/httpclient"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/pipeline"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/tasks"
	"github.com/spf13/cobra"
)

// taskCmd is the parent of `task get|list|delete|wait` per FR-026 / FR-027.
// It mirrors the cacheCmd pattern: help-only at the parent level, real work in
// each leaf so an agent calling `dfseo task` without a subcommand sees usage
// rather than a surprise side-effect.
var taskCmd = &cobra.Command{
	Use:   "task",
	Short: "Inspect and manage persisted async task records",
	Long: `Manage local records of async DataForSEO tasks (FR-025..FR-027).

When you submit a task-mode endpoint without --wait, the CLI persists a small
JSON record under ~/.config/dfseo/tasks/<id>.json so you can fetch the result
later with 'task get' or 'task wait'. The records contain the submission
endpoint, body, and timestamp — no credentials, nothing secret.

Subcommands:
  get     Fetch a task by id; emits status=in_progress and exits 0 if not ready.
  list    List all persisted task records.
  delete  Delete a local record (the task on DataForSEO is unaffected).
  wait    Block and poll until the task is ready (Ctrl-C prints a resume hint).`,
	RunE: func(cmd *cobra.Command, _ []string) error {
		return cmd.Help()
	},
}

var taskGetCmd = &cobra.Command{
	Use:   "get <id>",
	Short: "Fetch a persisted task; in_progress is not an error",
	Args:  cobra.ExactArgs(1),
	RunE:  runTaskGet,
}

var taskListCmd = &cobra.Command{
	Use:   "list",
	Short: "List persisted task records (newest first)",
	RunE:  runTaskList,
}

var taskDeleteCmd = &cobra.Command{
	Use:   "delete <id>",
	Short: "Delete a local task record (does not touch DataForSEO)",
	Args:  cobra.ExactArgs(1),
	RunE:  runTaskDelete,
}

var taskWaitCmd = &cobra.Command{
	Use:   "wait <id>",
	Short: "Block and poll task_get until ready; Ctrl-C prints resume hint",
	Args:  cobra.ExactArgs(1),
	RunE:  runTaskWait,
}

func init() {
	taskCmd.AddCommand(taskGetCmd)
	taskCmd.AddCommand(taskListCmd)
	taskCmd.AddCommand(taskDeleteCmd)
	taskCmd.AddCommand(taskWaitCmd)
	rootCmd.AddCommand(taskCmd)
}

// ----- test seams ------------------------------------------------------------

// taskClientFactory builds the http.Client used by task get/wait. Tests swap
// this for an httptest-backed factory so we don't need real credentials.
// A nil return falls back to the production path (httpclient.New + auth.Load).
var taskClientFactory func() (*httpclient.Client, error)

// taskStoreDir lets tests override the persisted-records root without setting
// XDG_CONFIG_HOME. Empty = use config.TaskDir().
var taskStoreDir string

// taskPollOpts overrides tasks.Poll's schedule + sleeper. Tests set a fast
// schedule so a multi-step poll resolves in milliseconds.
var taskPollOpts *tasks.PollOptions

// openTaskStore resolves the records directory and opens a Store. The dir
// resolution is shared by every subcommand so the override knob lives here.
func openTaskStore() (*tasks.Store, error) {
	dir := taskStoreDir
	if dir == "" {
		d, err := config.TaskDir()
		if err != nil {
			return nil, err
		}
		dir = d
	}
	return tasks.NewStore(dir)
}

// newTaskClient returns an httpclient.Client wired to the resolved env +
// credentials. Tests override taskClientFactory to point at httptest.
func newTaskClient() (*httpclient.Client, error) {
	if taskClientFactory != nil {
		return taskClientFactory()
	}
	cfg, err := config.Load()
	if err != nil {
		return nil, err
	}
	env, err := httpclient.ResolveEnv(cfg, cli.Active.Sandbox, cli.Active.Live)
	if err != nil {
		return nil, err
	}
	creds, src, err := auth.Load(cfg)
	if err != nil {
		return nil, err
	}
	if src == auth.SourceNone {
		return nil, errs.NewAuth(0, "no credentials — run 'dfseo init'")
	}
	return httpclient.New(httpclient.Options{
		Env:     env,
		Creds:   creds,
		Verbose: cli.Active.Verbose,
	})
}

// ----- path derivation -------------------------------------------------------

// resolveTaskGetPath returns the full task_get path for a stored record,
// preferring the explicit Record.TaskGetPath populated by the synthesizer
// at submit time and falling back to derivation from Endpoint for older
// records (or hand-written ones).
func resolveTaskGetPath(rec tasks.Record, id string) (string, error) {
	if p := strings.Trim(strings.TrimSpace(rec.TaskGetPath), "/"); p != "" {
		return p + "/" + id, nil
	}
	return taskGetPath(rec.Endpoint, id)
}

// taskGetPath converts a stored submit endpoint into the corresponding
// /task_get/advanced/<id> path. Used as a fallback when Record.TaskGetPath
// is not populated.
func taskGetPath(endpoint, id string) (string, error) {
	ep := strings.Trim(strings.TrimSpace(endpoint), "/")
	if ep == "" {
		return "", errs.NewFS("task record has empty endpoint")
	}
	// Forward-compat: caller already stored a task_get path.
	if strings.Contains(ep, "/task_get/") || strings.HasSuffix(ep, "/task_get") {
		return ep + "/" + id, nil
	}
	if !strings.HasSuffix(ep, "/task_post") && ep != "task_post" {
		return "", errs.NewFS(fmt.Sprintf(
			"task record endpoint %q does not end in 'task_post' (cannot derive task_get path)", endpoint))
	}
	base := strings.TrimSuffix(ep, "task_post")
	base = strings.TrimSuffix(base, "/")
	if base == "" {
		return "task_get/advanced/" + id, nil
	}
	return base + "/task_get/advanced/" + id, nil
}

// ----- get -------------------------------------------------------------------

// inProgressCodes are the DataForSEO status codes that mean "task accepted but
// not ready yet". 20100 is the canonical "Task In Queue"; the 4060x family is
// the rate/handler-limit family that callers should also treat as transient
// "try again later" rather than a hard failure.
var inProgressCodes = map[int]bool{
	20100: true, // Task In Queue
	40601: true, // Task Handler Limit Exceed (transient)
	40602: true, // Task Handler Limit Exceed (transient)
}

func runTaskGet(cmd *cobra.Command, args []string) error {
	id := args[0]

	store, err := openTaskStore()
	if err != nil {
		return err
	}
	rec, err := store.Get(id)
	if err != nil {
		return err
	}
	path, err := resolveTaskGetPath(rec, id)
	if err != nil {
		return err
	}

	client, err := newTaskClient()
	if err != nil {
		return err
	}

	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}

	raw, _, err := client.Get(ctx, path, nil)
	if err != nil {
		return err
	}

	if isInProgress(raw) {
		return emitTaskInProgress(cmd, id)
	}
	return emitTaskPipeline(cmd, raw)
}

// isInProgress detects the FR §4.6 "not ready" responses. We only inspect the
// envelope's top-level status_code and each tasks[].status_code — anything
// outside inProgressCodes (including 20000 with a populated result[]) means
// the response should flow through the normal pipeline.
func isInProgress(raw []byte) bool {
	var env struct {
		StatusCode int `json:"status_code"`
		Tasks      []struct {
			StatusCode int   `json:"status_code"`
			Result     []any `json:"result"`
		} `json:"tasks"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return false
	}
	if inProgressCodes[env.StatusCode] {
		// If any inner task is already done, prefer to return real data.
		for _, t := range env.Tasks {
			if len(t.Result) > 0 {
				return false
			}
		}
		return true
	}
	for _, t := range env.Tasks {
		if inProgressCodes[t.StatusCode] && len(t.Result) == 0 {
			return true
		}
	}
	return false
}

// emitTaskInProgress writes the FR §4.6 "not ready" envelope through the
// normal pipeline so --format toon|json|table all work. The shape is fixed:
// {ok: true, status: "in_progress", id: "<id>"}.
func emitTaskInProgress(cmd *cobra.Command, id string) error {
	body, err := json.Marshal(map[string]any{
		"ok":     true,
		"status": "in_progress",
		"id":     id,
	})
	if err != nil {
		return errs.NewFS(fmt.Sprintf("marshal in_progress payload: %v", err))
	}
	return emitTaskPipeline(cmd, body)
}

// emitTaskPipeline runs raw through pipeline.Run with the global flag set,
// matching how live commands render. We do not inject DefaultFields — the
// task subcommands are schema-agnostic.
func emitTaskPipeline(cmd *cobra.Command, raw []byte) error {
	out, err := pipeline.Run(raw, pipeline.Options{
		Format:  cli.Active.Format,
		Filter:  cli.Active.Filter,
		Raw:     cli.Active.Raw,
		Limit:   cli.Active.Limit,
		Summary: cli.Active.Summary,
	})
	if err != nil {
		return err
	}
	if _, werr := cmd.OutOrStdout().Write(out); werr != nil {
		return errs.NewFS(fmt.Sprintf("write stdout: %v", werr))
	}
	if !strings.HasSuffix(string(out), "\n") {
		_, _ = cmd.OutOrStdout().Write([]byte("\n"))
	}
	return nil
}

// ----- list ------------------------------------------------------------------

func runTaskList(cmd *cobra.Command, _ []string) error {
	store, err := openTaskStore()
	if err != nil {
		return err
	}
	recs, err := store.List()
	if err != nil {
		return err
	}
	if len(recs) == 0 {
		fmt.Fprintln(cmd.ErrOrStderr(), "(no persisted tasks)")
		return nil
	}

	// For json/toon we route through the same pipeline live commands use, so
	// --filter and --format Just Work. For the default (table) we format
	// directly with tabwriter — the pipeline's table encoder needs a uniform
	// shape and the table here is intentionally fixed (id, endpoint, time).
	format := strings.ToLower(strings.TrimSpace(cli.Active.Format))
	if format == "" || format == "table" {
		return writeTaskListTable(cmd.OutOrStdout(), recs)
	}

	payload, err := marshalTaskList(recs)
	if err != nil {
		return err
	}
	return emitTaskPipeline(cmd, payload)
}

func writeTaskListTable(w io.Writer, recs []tasks.Record) error {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tENDPOINT\tSUBMITTED_AT")
	for _, r := range recs {
		fmt.Fprintf(tw, "%s\t%s\t%s\n",
			r.ID, r.Endpoint, r.SubmittedAt.UTC().Format("2006-01-02T15:04:05Z"))
	}
	return tw.Flush()
}

// marshalTaskList builds the {tasks: [...]} envelope used for json/toon
// listings. SubmittedAt is normalized to RFC3339 UTC so output is stable
// across timezones and decoders.
func marshalTaskList(recs []tasks.Record) ([]byte, error) {
	out := make([]map[string]any, 0, len(recs))
	for _, r := range recs {
		out = append(out, map[string]any{
			"id":           r.ID,
			"endpoint":     r.Endpoint,
			"submitted_at": r.SubmittedAt.UTC().Format("2006-01-02T15:04:05Z"),
		})
	}
	body, err := json.Marshal(map[string]any{"tasks": out})
	if err != nil {
		return nil, errs.NewFS(fmt.Sprintf("marshal task list: %v", err))
	}
	return body, nil
}

// ----- delete ----------------------------------------------------------------

func runTaskDelete(cmd *cobra.Command, args []string) error {
	id := args[0]
	store, err := openTaskStore()
	if err != nil {
		return err
	}
	if err := store.Delete(id); err != nil {
		return err
	}
	// FR-026 wording is exact: "the task on DataForSEO is unaffected". Keep it
	// verbatim; the integration test asserts this string.
	fmt.Fprintf(cmd.ErrOrStderr(),
		"deleted local record for %s (the task on DataForSEO is unaffected)\n", id)
	return nil
}

// ----- wait ------------------------------------------------------------------

// taskWaitInterruptCode is the conventional exit code for a SIGINT-terminated
// foreground process (128 + SIGINT(2)). FR-027's Ctrl-C path uses it so shell
// scripts can detect "user cancelled" distinctly from a normal failure.
const taskWaitInterruptCode = 130

// taskPollable adapts a (client, path) pair to the tasks.Pollable interface.
// Each Fetch fires exactly one HTTP GET. ready=true is reported only when the
// response has at least one tasks[].result[] element; in_progress codes and
// empty result slices both report ready=false so Poll keeps cycling.
type taskPollable struct {
	client *httpclient.Client
	path   string
	last   []byte // most recent response, returned to the caller on success
}

func (p *taskPollable) Fetch(ctx context.Context) (bool, []byte, error) {
	raw, _, err := p.client.Get(ctx, p.path, nil)
	if err != nil {
		return false, nil, err
	}
	p.last = raw

	if isInProgress(raw) {
		return false, nil, nil
	}

	// Treat absence of any non-empty result[] as "still cooking" too, so a
	// 20000 envelope with empty tasks[] doesn't prematurely exit. Real ready
	// responses always carry at least one populated result block.
	if !hasAnyResult(raw) {
		return false, nil, nil
	}
	return true, raw, nil
}

func hasAnyResult(raw []byte) bool {
	var env struct {
		Tasks []struct {
			Result []any `json:"result"`
		} `json:"tasks"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return false
	}
	for _, t := range env.Tasks {
		if len(t.Result) > 0 {
			return true
		}
	}
	return false
}

func runTaskWait(cmd *cobra.Command, args []string) error {
	id := args[0]

	store, err := openTaskStore()
	if err != nil {
		return err
	}
	rec, err := store.Get(id)
	if err != nil {
		return err
	}
	path, err := resolveTaskGetPath(rec, id)
	if err != nil {
		return err
	}

	client, err := newTaskClient()
	if err != nil {
		return err
	}

	parent := cmd.Context()
	if parent == nil {
		parent = context.Background()
	}
	// signal.NotifyContext lets a Ctrl-C cancel the context. The caller in
	// main.go propagates the resulting *errs.Error to errs.ExitCode, which
	// we override below for the SIGINT path so the shell sees 130.
	ctx, stop := signal.NotifyContext(parent, os.Interrupt)
	defer stop()

	pollable := &taskPollable{client: client, path: path}
	raw, perr := tasks.Poll(ctx, pollable, taskPollOpts)
	if perr != nil {
		// Ctrl-C: print the FR-027 resume hint to stderr and surface a typed
		// error whose Kind maps to exit 130. We deliberately do NOT route
		// through emitTaskPipeline — the user wants an actionable string,
		// not a TOON/JSON envelope.
		if errIsCanceled(ctx, perr) {
			fmt.Fprintf(cmd.ErrOrStderr(),
				"interrupted. resume with: dfseo task get %s\nrecord: %s\n",
				id, store.Path(id))
			return &interruptError{id: id}
		}
		return perr
	}
	return emitTaskPipeline(cmd, raw)
}

// errIsCanceled is the condition for "user hit Ctrl-C during Poll". Either the
// poll context carries a Canceled flag (signal.NotifyContext fired) or Poll
// itself returned context.Canceled / context.DeadlineExceeded verbatim.
func errIsCanceled(ctx context.Context, err error) bool {
	if ctx.Err() == context.Canceled {
		return true
	}
	return err == context.Canceled || err == context.DeadlineExceeded
}

// interruptError is the SIGINT marker. It implements the errs interface
// surface (StatusMessage + Kind) just enough for errs.ExitCode to map it to
// 130 — we don't reuse a real Kind constant because none of them are 130.
//
// errs.ExitCode falls back to KindUsage (1) for unrecognized errors, so this
// type defines its own Code() method and main.go intercepts it.
type interruptError struct {
	id string
}

func (e *interruptError) Error() string {
	return fmt.Sprintf("task wait %s interrupted", e.id)
}

// ExitCode lets the top-level main.go check for interruptError and exit 130.
// Kept as a method (not a free function) so the marker is self-contained.
func (e *interruptError) ExitCode() int { return taskWaitInterruptCode }
