package registry

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/KLIXPERT-io/dataforseo-cli/internal/auth"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/cache"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/cli"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/config"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/errs"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/httpclient"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/logs"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/pipeline"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/tasks"
	"github.com/spf13/cobra"
)

// ClientFactory builds an httpclient.Client for the given env+creds. Threaded
// through Deps so tests can substitute a fake transport without touching the
// http package.
//
// cmdPath is the cobra command path (space-joined, e.g.
// "serp google organic live") and is stamped onto every emitted log
// Entry by the http layer. logger is the per-process logs.Writer; pass
// logs.NoopWriter{} in tests.
type ClientFactory func(env httpclient.Env, creds httpclient.Credentials, cmdPath string, logger logs.Writer) (*httpclient.Client, error)

// Deps bundles everything a synthesized RunE needs to execute a request. The
// synthesizer closes over a single Deps instance for the life of the process
// — all commands share the same cache Store, config, and factory.
//
// Store is either supplied directly (tests) or resolved lazily via
// StoreProvider (production). StoreProvider wins when non-nil because the
// process-wide cache handle is populated in PersistentPreRunE, which runs
// AFTER Install has already snapshotted Deps. A bare pointer would capture
// the pre-PreRunE nil value and never update; the provider closes the gap.
type Deps struct {
	Cfg           *config.Config
	Store         *cache.Store // direct injection; wins over StoreProvider when non-nil
	StoreProvider func() *cache.Store
	Globals       *cli.Globals  // live view into --format / --filter / --sandbox / etc.
	NewClient     ClientFactory // required; built by cmd/dfseo wiring

	// Tasks is the persistent task-record store used by task-mode entries
	// (FR-025). When nil the production cmd-layer wiring lazily creates one
	// in ~/.config/dfseo/tasks via TasksStoreProvider; tests inject directly.
	Tasks         *tasks.Store
	TasksProvider func() (*tasks.Store, error)

	// PollOpts overrides the FR-027 poll schedule. Production leaves this
	// zero (DefaultSchedule); tests inject a millisecond schedule via
	// SetPollOptsForTest.
	PollOpts *tasks.PollOptions

	// Now is a clock seam used when stamping Record.SubmittedAt. Defaults
	// to time.Now when nil. Tests can pin a fixed timestamp for golden
	// comparisons.
	Now func() time.Time

	// Logger is the request-log writer (FR-041). Production wires the
	// process-wide logs.FileWriter; tests default to logs.NoopWriter so
	// fixtures don't write to ~/.config/dfseo. When nil, the synthesizer
	// substitutes a no-op so call sites never have to nil-check.
	Logger logs.Writer
}

// store returns the active cache store, preferring direct injection.
func (d Deps) store() *cache.Store {
	if d.Store != nil {
		return d.Store
	}
	if d.StoreProvider != nil {
		return d.StoreProvider()
	}
	return nil
}

// tasksStore returns the active task-record store, preferring direct
// injection. Returns nil + error when the provider is wired but fails;
// nil + nil when neither is configured (the task-mode branch then errors
// with a useful FS hint).
func (d Deps) tasksStore() (*tasks.Store, error) {
	if d.Tasks != nil {
		return d.Tasks, nil
	}
	if d.TasksProvider != nil {
		return d.TasksProvider()
	}
	return nil, nil
}

// now returns the configured clock or time.Now.
func (d Deps) now() time.Time {
	if d.Now != nil {
		return d.Now()
	}
	return time.Now()
}

// logger returns the configured Writer, defaulting to a no-op so callers
// never have to nil-check.
func (d Deps) logger() logs.Writer {
	if d.Logger != nil {
		return d.Logger
	}
	return logs.NoopWriter{}
}

// DefaultClientFactory is the production ClientFactory. Tests can replace it.
func DefaultClientFactory(env httpclient.Env, creds httpclient.Credentials, cmdPath string, logger logs.Writer) (*httpclient.Client, error) {
	return httpclient.New(httpclient.Options{
		Env:     env,
		Creds:   creds,
		Verbose: cli.Active.Verbose,
		Logger:  logger,
		Cmd:     cmdPath,
	})
}

// Install walks reg and attaches synthesized subcommands to root. Idempotent
// only at the "one Install per root" granularity — calling twice will create
// duplicate cobra children and cobra will panic on Execute.
//
// Subcommand-path collisions: the v3 OpenAPI spec sometimes registers both a
// bare path X and a deeper path X/Y (e.g. on_page/content_parsing and
// on_page/content_parsing/live). Cobra would happily emit two children named
// X under the same parent — one runnable, one with subtree — which renders as
// a duplicated --help line and breaks dispatch. We resolve this by promoting
// the bare leaf onto the (already-created) parent node so a single command
// hosts BOTH the RunE for the bare path AND the deeper subcommands.
func Install(root *cobra.Command, reg *Registry, deps Deps) error {
	if reg == nil {
		return nil
	}

	// categoryNodes keeps intermediate *cobra.Command pointers shared across
	// entries so `dfseo serp google organic live` and
	// `dfseo serp google organic live/regular` land under the same parent.
	// Key is the "/"-joined path segments from root; value is the node.
	categoryNodes := map[string]*cobra.Command{}
	categoryNodes[""] = root

	for _, e := range reg.Entries {
		entry := e // capture

		// Build (or reuse) each parent node along the Category → Subcommand
		// chain. The last segment is where we attach the runnable leaf.
		segs := append([]string{entry.Category}, entry.Subcommand...)
		parent := root
		for i := 0; i < len(segs)-1; i++ {
			key := strings.Join(segs[:i+1], "/")
			if node, ok := categoryNodes[key]; ok {
				parent = node
				continue
			}
			node := &cobra.Command{
				Use:   segs[i],
				Short: fmt.Sprintf("%s commands", strings.Join(segs[:i+1], " ")),
			}
			parent.AddCommand(node)
			categoryNodes[key] = node
			parent = node
		}

		leafKey := strings.Join(segs, "/")
		leafName := segs[len(segs)-1]

		// Collision case 1: a parent node has already been registered at
		// this exact path (we're a bare leaf shadowed by a deeper sibling).
		// Promote the leaf onto the existing parent so the same command name
		// hosts both Run + children.
		if existing, ok := categoryNodes[leafKey]; ok {
			existing.Short = entry.Description
			existing.Long = buildLongHelp(entry)
			existing.RunE = makeRunE(entry, deps)
			bindFlags(existing, entry.Flags)
			bindPathParamFlags(existing, entry.PathParams)
			if entry.Mode == ModeTask {
				existing.Flags().Bool("wait", false, "block and poll until the task is ready (FR-027)")
			}
			continue
		}

		leaf := &cobra.Command{
			Use:   leafName,
			Short: entry.Description,
			Long:  buildLongHelp(entry),
			RunE:  makeRunE(entry, deps),
		}
		bindFlags(leaf, entry.Flags)
		bindPathParamFlags(leaf, entry.PathParams)

		// Task-mode endpoints get a --wait flag (FR-027). Without it the
		// command submits and exits 0; with it we poll until ready and
		// run the result through the normal output pipeline.
		if entry.Mode == ModeTask {
			leaf.Flags().Bool("wait", false, "block and poll until the task is ready (FR-027)")
		}

		// Batch-input endpoints get --file / --concurrency / --dry-run
		// (FR-028..FR-031). We add them regardless of mode — task-mode batch
		// is conceivable but not wired in MVP; the flags simply go unused
		// there.
		if findBatchFlag(entry) != nil {
			bindBatchFlags(leaf)
		}

		// Collision case 2: a sibling leaf with the same name already
		// exists (rare; could occur if two registry entries had identical
		// subcommand paths but different `path:` fields). Skip the second
		// to keep --help clean — the duplicate-path validator in the
		// loader normally catches this earlier.
		if hasChildNamed(parent, leafName) {
			continue
		}
		parent.AddCommand(leaf)
		// Track the leaf as a node so any future deeper entry can adopt
		// it as its parent (and vice versa).
		categoryNodes[leafKey] = leaf
	}

	return nil
}

// hasChildNamed reports whether parent already has a direct subcommand named
// name. Cobra's command tree exposes Commands() but not a name lookup, so we
// scan once.
func hasChildNamed(parent *cobra.Command, name string) bool {
	for _, c := range parent.Commands() {
		if c.Name() == name {
			return true
		}
	}
	return false
}

// bindPathParamFlags binds one cobra string flag per declared PathParam.
// The synthesizer substitutes the flag value into the URL at request time
// (see substitutePath). Required path-params are marked required so cobra
// surfaces a usage error before any HTTP work happens.
func bindPathParamFlags(cmd *cobra.Command, params []PathParam) {
	for _, p := range params {
		help := p.Help
		if help == "" {
			help = "OpenAPI path parameter " + p.Name
		}
		cmd.Flags().String(p.Name, "", help)
		if p.Required {
			_ = cmd.MarkFlagRequired(p.Name)
		}
	}
}

// substitutePath fills `{name}` placeholders in entry.Path with the per-flag
// values declared by entry.PathParams. Optional params left unset cause the
// trailing `/{name}` segment to be stripped, falling back to the bare
// endpoint. The substitution walks right-to-left so optional-trailing strips
// compose correctly when an entry declares more than one path-param.
//
// Returns the substituted path. The second return is true when at least one
// param value was substituted in (for callers that need to know the URL was
// parameterised — currently unused, but cheap to expose).
func substitutePath(cmd *cobra.Command, entry Entry) (string, bool, error) {
	if len(entry.PathParams) == 0 {
		return entry.Path, false, nil
	}
	path := entry.Path
	substituted := false
	// Right-to-left so a trailing-strip on an optional param doesn't remove
	// the path-tail an earlier param would substitute into.
	for i := len(entry.PathParams) - 1; i >= 0; i-- {
		p := entry.PathParams[i]
		val, err := cmd.Flags().GetString(p.Name)
		if err != nil {
			return "", false, errs.NewUsage(fmt.Sprintf("path-param %s: %v", p.Name, err))
		}
		placeholder := "{" + p.Name + "}"
		if val != "" {
			path = strings.ReplaceAll(path, placeholder, val)
			substituted = true
			continue
		}
		if p.Required {
			return "", false, errs.NewUsage(fmt.Sprintf(
				"path-param --%s is required for %s", p.Name, entry.Path))
		}
		// Optional and unset: strip the trailing `/{name}` segment.
		trailing := "/" + placeholder
		if strings.HasSuffix(path, trailing) {
			path = strings.TrimSuffix(path, trailing)
			continue
		}
		// Defensive: if the placeholder isn't trailing for some reason
		// (e.g. middle of path), we can't safely strip it. Surface as a
		// usage error rather than ship a literal `{name}` to the API.
		return "", false, errs.NewUsage(fmt.Sprintf(
			"path-param --%s is positionally non-trailing in %s; cannot drop when unset",
			p.Name, entry.Path))
	}
	return path, substituted, nil
}

// bindFlags registers each Flag on the cobra command. Required flags are
// marked via cobra.MarkFlagRequired. Shorthand is only applied when exactly
// one character is given.
func bindFlags(cmd *cobra.Command, flags []Flag) {
	for _, f := range flags {
		short := strings.TrimSpace(f.Short)
		help := f.Help
		switch f.Type {
		case "string":
			def := asString(f.Default)
			if short != "" && len(short) == 1 {
				cmd.Flags().StringP(f.Name, short, def, help)
			} else {
				cmd.Flags().String(f.Name, def, help)
			}
		case "int":
			def := asInt(f.Default)
			if short != "" && len(short) == 1 {
				cmd.Flags().IntP(f.Name, short, def, help)
			} else {
				cmd.Flags().Int(f.Name, def, help)
			}
		case "bool":
			def := asBool(f.Default)
			if short != "" && len(short) == 1 {
				cmd.Flags().BoolP(f.Name, short, def, help)
			} else {
				cmd.Flags().Bool(f.Name, def, help)
			}
		case "stringSlice":
			def := asStringSlice(f.Default)
			if short != "" && len(short) == 1 {
				cmd.Flags().StringSliceP(f.Name, short, def, help)
			} else {
				cmd.Flags().StringSlice(f.Name, def, help)
			}
		case "duration":
			def := asDuration(f.Default)
			if short != "" && len(short) == 1 {
				cmd.Flags().DurationP(f.Name, short, def, help)
			} else {
				cmd.Flags().Duration(f.Name, def, help)
			}
		default:
			// validateEntry already rejected this, so reaching here is a
			// programming error — fall back to string to avoid a panic.
			cmd.Flags().String(f.Name, asString(f.Default), help)
		}
		if f.Required && !f.Batch {
			// Batch-enabled flags are conceptually "required" but the user
			// can satisfy that requirement via --file or non-TTY stdin
			// (FR-028 / FR-029). The runBatchMode dispatcher does the
			// presence check across all three sources and emits its own
			// usage error when none applied.
			_ = cmd.MarkFlagRequired(f.Name)
		}
	}
}

// makeRunE returns the RunE closure that performs the actual DataForSEO call.
// Kept as a free function (not a method) so tests can construct minimal
// Deps + Entry combinations without spinning up the whole registry.
func makeRunE(entry Entry, deps Deps) func(*cobra.Command, []string) error {
	return func(cmd *cobra.Command, _ []string) error {
		// 1. Task-mode endpoints take a separate path: submit, persist a
		//    Record, and either exit 0 or poll-then-pipeline depending on
		//    --wait (FR-025, FR-027). They deliberately bypass the cache —
		//    submission is unique per call and task_get state changes by
		//    definition.
		if entry.Mode == ModeTask {
			return runTaskMode(cmd, entry, deps)
		}

		// 1b. Batch-mode endpoints. Detection is FR-028..FR-031:
		//     entry declares one stringSlice flag with batch=true. The
		//     dispatcher always routes here so the user gets a structured
		//     usage error when no items source resolves, instead of
		//     leaking through to single-call mode with an empty body.
		if bf := findBatchFlag(entry); bf != nil {
			items, source, ierr := resolveBatchItems(cmd, bf)
			if ierr != nil {
				return ierr
			}
			return runBatchMode(cmd, entry, deps, bf, items, source)
		}

		// 2. Resolve env from flags + config.
		env, err := httpclient.ResolveEnv(deps.Cfg, deps.Globals.Sandbox, deps.Globals.Live)
		if err != nil {
			return err
		}

		// 3. Load credentials. Missing → NewAuth (exit 2) with a clear hint.
		creds, src, err := auth.Load(deps.Cfg)
		if err != nil {
			return err
		}
		if src == auth.SourceNone {
			return errs.NewAuth(0, "no credentials — run 'dfseo init'")
		}

		// 4. Compose the outbound request: merge entry.Defaults with per-flag
		//    values into either a body (POST) or query (GET).
		body, query, ferr := composeRequest(cmd, entry)
		if ferr != nil {
			return ferr
		}

		// 4b. Substitute path-params into the URL. For entries without any
		//     path-params this is a no-op returning entry.Path. The
		//     substituted path becomes the cache-key input + the wire URL,
		//     so each (path, value) combination produces a distinct cache
		//     bucket as required by FR-021.
		wirePath, _, perr := substitutePath(cmd, entry)
		if perr != nil {
			return perr
		}

		// 5. Derive cache key (env-namespaced per FR-021). The body used in the
		//    key is the composed request; for GETs we pass the query map so
		//    different queries produce different keys.
		cacheEnv := mapCacheEnv(env)
		keyInput := any(body)
		if entry.Method == "GET" {
			keyInput = query
		}
		key, err := cache.DeriveKey(cacheEnv, entry.Method, wirePath, keyInput)
		if err != nil {
			return err
		}

		// 6. Cache lookup (unless --no-cache or no Store).
		store := deps.store()
		ctx := cmd.Context()
		if ctx == nil {
			ctx = context.Background()
		}
		if deps.Globals.LogOff {
			ctx = logs.WithDisabled(ctx)
		}
		bypass := deps.Globals.NoCache || store == nil
		if !bypass {
			if hit, ok, _ := store.Lookup(key, cacheEnv); ok {
				n, werr := runPipelineAndWrite(cmd, hit.Body, entry, deps.Globals)
				if werr != nil {
					return werr
				}
				// Cache-hit emits its own Entry — no HTTP roundtrip
				// happened, so the http layer never gets a chance.
				deps.logger().Write(ctx, logs.Entry{
					TS:         deps.now().UTC(),
					Cmd:        commandPath(cmd),
					Env:        string(env),
					Endpoint:   wirePath,
					Cache:      logs.CacheHit,
					Credits:    0,
					LatencyMS:  0,
					StatusCode: 200,
					SizeBytes:  logs.SizeOf(hit.Body),
				})
				cli.RecordTelemetry(cli.Telemetry{
					CacheStatus: "hit",
					Age:         deps.now().Sub(hit.CachedAt),
					OutputBytes: n,
					Credits:     0,
				})
				return nil
			}
		}

		// 7. Fetch from DataForSEO. Tag ctx with the cache state so the
		//    http layer's emitted Entry reflects bypass vs. miss.
		state := logs.CacheMiss
		if bypass {
			state = logs.CacheBypass
		}
		ctx = httpclient.WithCacheState(ctx, state)

		client, err := deps.NewClient(env, creds, commandPath(cmd), deps.logger())
		if err != nil {
			return err
		}

		var raw []byte
		var status int
		switch entry.Method {
		case "GET":
			raw, status, err = client.Get(ctx, wirePath, query)
		case "POST":
			// DataForSEO v3 POST endpoints expect a JSON array of tasks at the
			// top level (status_code 40503 if you send a bare object). We
			// always batch-of-one here; the cache key stays keyed on the
			// unwrapped body so wrapping is invisible to the cache.
			raw, status, err = client.Post(ctx, wirePath, []any{body})
		default:
			return errs.NewUsage(fmt.Sprintf("unsupported method %q for %s", entry.Method, entry.Path))
		}
		_ = status
		if err != nil {
			return err
		}

		// 8. Cache put. Precedence: --cache-ttl > entry override > cfg default.
		if !deps.Globals.NoCache && store != nil {
			ttl := resolveTTL(deps.Globals.CacheTTL, entry.TTLOverride, deps.Cfg)
			if ttl > 0 {
				_ = store.Put(key, cacheEnv, entry.Category, entry.Method, wirePath, raw, ttl, keyInput)
			}
		}

		n, werr := runPipelineAndWrite(cmd, raw, entry, deps.Globals)
		if werr != nil {
			return werr
		}
		// Cache status reflects what happened on THIS invocation: "miss" when
		// the cache was consulted (and missed), "off" when --no-cache or no
		// store. Either way, credits are non-zero — the request hit the wire.
		cacheStatus := "miss"
		if deps.Globals.NoCache || store == nil {
			cacheStatus = "off"
		}
		cli.RecordTelemetry(cli.Telemetry{
			CacheStatus: cacheStatus,
			Age:         0,
			OutputBytes: n,
			// We don't know the per-endpoint credit cost programmatically yet
			// (entry.CreditCost is a free-form string for help). Until that's
			// structured, surface a "1" placeholder — non-zero conveys "hit
			// the wire" which is the actionable bit for FR-017's audience.
			Credits: 1,
		})
		return nil
	}
}

// runPipelineAndWrite funnels cached or fresh bytes through pipeline.Run using
// the global flag set + entry-specific default fields, and writes the
// formatted result to stdout. The first return is the number of stdout bytes
// — used by the FR-017 telemetry emitter for the tokens approximation.
func runPipelineAndWrite(cmd *cobra.Command, raw []byte, entry Entry, g *cli.Globals) (int, error) {
	out, err := pipeline.Run(raw, pipeline.Options{
		Format:        g.Format,
		Filter:        g.Filter,
		Raw:           g.Raw,
		Limit:         g.Limit,
		Summary:       g.Summary,
		DefaultFields: entry.DefaultFields,
	})
	if err != nil {
		return 0, err
	}
	n, werr := cmd.OutOrStdout().Write(out)
	if werr != nil {
		return n, errs.NewFS(fmt.Sprintf("write stdout: %v", werr))
	}
	if !strings.HasSuffix(string(out), "\n") {
		extra, _ := cmd.OutOrStdout().Write([]byte("\n"))
		n += extra
	}
	return n, nil
}

// composeRequest merges entry.Defaults with per-flag values. POST endpoints
// produce a body map; GET endpoints produce a url.Values. Flags with no set
// value (and no default) are dropped entirely so we don't send `""` for a
// field the user didn't touch.
func composeRequest(cmd *cobra.Command, entry Entry) (map[string]any, url.Values, error) {
	body := make(map[string]any)
	for k, v := range entry.Defaults {
		body[k] = v
	}
	query := url.Values{}
	for k, v := range entry.Defaults {
		// For GETs, Defaults get stringified into the query. We coerce via
		// fmt.Sprint so nested maps (unusual for GET) still serialize.
		query.Set(k, fmt.Sprint(v))
	}

	for _, f := range entry.Flags {
		changed := cmd.Flags().Changed(f.Name)
		// Resolve the target key — caller-specified body_key/query_key win,
		// else fall back to the flag name.
		bodyKey := f.BodyKey
		if bodyKey == "" {
			bodyKey = f.Name
		}
		queryKey := f.QueryKey
		if queryKey == "" {
			queryKey = f.Name
		}

		if !changed {
			// Not set on the CLI. If a default exists in the Flag, apply it
			// (cobra already stored it, but we need it in our body/query map
			// for the cache key + outbound payload).
			if f.Default == nil {
				continue
			}
		}

		switch f.Type {
		case "string":
			v, err := cmd.Flags().GetString(f.Name)
			if err != nil {
				return nil, nil, errs.NewUsage(fmt.Sprintf("flag %s: %v", f.Name, err))
			}
			if v == "" && !changed {
				continue
			}
			if entry.Method == "POST" {
				body[bodyKey] = v
			} else {
				query.Set(queryKey, v)
			}
		case "int":
			v, err := cmd.Flags().GetInt(f.Name)
			if err != nil {
				return nil, nil, errs.NewUsage(fmt.Sprintf("flag %s: %v", f.Name, err))
			}
			if entry.Method == "POST" {
				body[bodyKey] = v
			} else {
				query.Set(queryKey, fmt.Sprintf("%d", v))
			}
		case "bool":
			v, err := cmd.Flags().GetBool(f.Name)
			if err != nil {
				return nil, nil, errs.NewUsage(fmt.Sprintf("flag %s: %v", f.Name, err))
			}
			if entry.Method == "POST" {
				body[bodyKey] = v
			} else {
				query.Set(queryKey, fmt.Sprintf("%t", v))
			}
		case "stringSlice":
			v, err := cmd.Flags().GetStringSlice(f.Name)
			if err != nil {
				return nil, nil, errs.NewUsage(fmt.Sprintf("flag %s: %v", f.Name, err))
			}
			if len(v) == 0 && !changed {
				continue
			}
			if entry.Method == "POST" {
				body[bodyKey] = v
			} else {
				query[queryKey] = v
			}
		case "duration":
			v, err := cmd.Flags().GetDuration(f.Name)
			if err != nil {
				return nil, nil, errs.NewUsage(fmt.Sprintf("flag %s: %v", f.Name, err))
			}
			if entry.Method == "POST" {
				body[bodyKey] = v.String()
			} else {
				query.Set(queryKey, v.String())
			}
		}
	}

	// We return the flat task map here. makeRunE wraps it in a one-element
	// array before POSTing (DataForSEO's batch-of-N convention) — keeping
	// the unwrapped form on this side means cache keys stay stable.
	return body, query, nil
}

// commandPath returns the space-joined cobra path from root to cmd
// (e.g. "serp google organic live"), used to tag log entries with the
// user-facing CLI surface. The root segment ("dfseo") is omitted.
func commandPath(cmd *cobra.Command) string {
	parts := []string{}
	for c := cmd; c != nil && c.HasParent(); c = c.Parent() {
		parts = append([]string{c.Name()}, parts...)
	}
	return strings.Join(parts, " ")
}

// mapCacheEnv converts httpclient.Env to cache.Env. Kept as a function so the
// enum mapping is explicit and lint can catch additions on either side.
func mapCacheEnv(env httpclient.Env) cache.Env {
	switch env {
	case httpclient.EnvSandbox:
		return cache.EnvSandbox
	default:
		return cache.EnvLive
	}
}

// resolveTTL picks the effective cache TTL for a request. Precedence:
// --cache-ttl (>0) > entry.TTLOverride (>0) > cfg.Cache.DefaultTTL > 24h.
// Returns 0 to indicate "do not cache".
func resolveTTL(flagTTL, entryTTL time.Duration, cfg *config.Config) time.Duration {
	if flagTTL != 0 {
		return flagTTL
	}
	if entryTTL > 0 {
		return entryTTL
	}
	if cfg != nil && cfg.Cache.DefaultTTL != "" {
		if d, err := time.ParseDuration(cfg.Cache.DefaultTTL); err == nil {
			return d
		}
	}
	return 24 * time.Hour
}

// buildLongHelp assembles the FR-032 help body. Order:
//  1. HelpText
//  2. Mode badge
//  3. Credit cost
//  4. Example
//  5. Response sample
func buildLongHelp(e Entry) string {
	var b strings.Builder

	if e.HelpText != "" {
		b.WriteString(e.HelpText)
		b.WriteString("\n\n")
	}

	mode := strings.ToUpper(e.Mode)
	if mode == "" {
		mode = "LIVE"
	}
	b.WriteString("Mode: ")
	b.WriteString(mode)
	b.WriteString("\n")

	cost := strings.TrimSpace(e.CreditCost)
	if cost == "" {
		cost = "unknown"
	}
	b.WriteString("Credit cost: ")
	b.WriteString(cost)
	b.WriteString("\n")

	if ex := strings.TrimSpace(e.Example); ex != "" {
		b.WriteString("\nExample:\n  ")
		b.WriteString(ex)
		b.WriteString("\n")
	}

	b.WriteString("\nResponse sample:\n")
	b.WriteString("-------------------\n")
	sample := strings.TrimSpace(e.ResponseSample)
	if sample == "" {
		b.WriteString("(no sample available yet)\n")
	} else {
		b.WriteString(sample)
		if !strings.HasSuffix(sample, "\n") {
			b.WriteString("\n")
		}
	}
	b.WriteString("-------------------\n")

	return b.String()
}

// -- type coercion helpers for flag defaults loaded from YAML (any) -----------

func asString(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case nil:
		return ""
	default:
		return fmt.Sprint(t)
	}
}

func asInt(v any) int {
	switch t := v.(type) {
	case int:
		return t
	case int64:
		return int(t)
	case float64:
		return int(t)
	case string:
		// YAML numbers decoded as strings are rare; tolerate it.
		var n int
		_, _ = fmt.Sscanf(t, "%d", &n)
		return n
	}
	return 0
}

func asBool(v any) bool {
	switch t := v.(type) {
	case bool:
		return t
	case string:
		return strings.EqualFold(t, "true")
	}
	return false
}

func asStringSlice(v any) []string {
	switch t := v.(type) {
	case []string:
		return t
	case []any:
		out := make([]string, 0, len(t))
		for _, el := range t {
			out = append(out, asString(el))
		}
		return out
	case string:
		if t == "" {
			return nil
		}
		return []string{t}
	}
	return nil
}

func asDuration(v any) time.Duration {
	switch t := v.(type) {
	case time.Duration:
		return t
	case string:
		if d, err := time.ParseDuration(t); err == nil {
			return d
		}
	case int:
		return time.Duration(t) * time.Second
	case int64:
		return time.Duration(t) * time.Second
	}
	return 0
}
