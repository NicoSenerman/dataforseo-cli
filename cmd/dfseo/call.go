package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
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
	"github.com/spf13/cobra"
)

// callFlags is the per-invocation state for `dfseo call`. Kept as package
// vars (not a closure) so the flags can be re-read in the RunE without
// threading a struct through. The root command is also a package var, so this
// matches the house style.
var (
	callMethod   string
	callBody     string
	callBodyFile string
)

var callCmd = &cobra.Command{
	Use:   "call <path>",
	Short: "Generic escape hatch for any DataForSEO v3 path",
	Long: `call is the FR-002 escape hatch: it authenticates, respects --sandbox / --live
routing, honors the local cache, and streams the response through the standard
formatting pipeline (--format / --filter / --limit / --raw) — all without the
target path needing a registry entry.

Use it whenever a path is missing from the synthesized subcommand tree, or to
experiment with new endpoints before editing the YAML registry.

Caching
-------
Responses are keyed by (env, method, path, canonical(body)) and stored under
the "_call" category so they don't collide with first-class endpoint caches.
--no-cache and --cache-ttl work exactly like they do on synthesized commands.

Routing
-------
--sandbox routes to sandbox.dataforseo.com; --live overrides the configured
default. Credentials flow from DFSEO_LOGIN/DFSEO_PASSWORD first, then the OS
keychain (configured via 'dfseo init').

Body
----
Pass the JSON payload inline with --body, or from disk with --body-file.
DataForSEO expects most POST endpoints wrapped in a JSON array; send the body
as you would to the raw API — call does not wrap or transform it.`,
	Example: `  dfseo call serp/google/organic/live/regular \
    --method POST \
    --body '[{"language_code":"en","keyword":"pizza","location_code":2840}]'

  dfseo call appendix/user_data --method GET

  dfseo call serp/google/organic/live/regular --body-file request.json`,
	Args: cobra.ExactArgs(1),
	RunE: runCall,
}

func init() {
	callCmd.Flags().StringVar(&callMethod, "method", "POST",
		"HTTP method (GET or POST)")
	callCmd.Flags().StringVar(&callBody, "body", "",
		"inline JSON request body")
	callCmd.Flags().StringVar(&callBodyFile, "body-file", "",
		"path to a JSON file containing the request body")
	rootCmd.AddCommand(callCmd)
}

// runCall implements FR-002. It deliberately mirrors the synthesized RunE in
// internal/registry/synthesize.go so bug fixes to one path track the other —
// but avoids importing synthesize to dodge a cycle (main already imports
// registry for Install).
func runCall(cmd *cobra.Command, args []string) error {
	path := args[0]
	if strings.HasPrefix(path, "/") {
		return errs.NewUsage(fmt.Sprintf("path %q must not start with '/' (base URL already includes /v3/)", path))
	}

	method := strings.ToUpper(strings.TrimSpace(callMethod))
	if method != "GET" && method != "POST" {
		return errs.NewUsage(fmt.Sprintf("--method %q invalid (want GET or POST)", callMethod))
	}

	// --body and --body-file are mutually exclusive. Both-empty is fine (e.g.
	// a GET, or a POST that only needs auth to return account data).
	if callBody != "" && callBodyFile != "" {
		return errs.NewUsage("--body and --body-file are mutually exclusive")
	}

	rawBody, err := readCallBody()
	if err != nil {
		return err
	}

	// Validate the body as JSON up front so a malformed payload doesn't spend
	// a round-trip before failing. We preserve the user-provided bytes for
	// the actual send (so re-ordering keys / whitespace isn't lost) and only
	// use the parsed form for the cache key.
	var parsed any
	if len(rawBody) > 0 {
		dec := json.NewDecoder(bytes.NewReader(rawBody))
		dec.UseNumber()
		if err := dec.Decode(&parsed); err != nil {
			return errs.NewUsage(fmt.Sprintf("--body is not valid JSON: %v", err))
		}
	}

	// Load config + creds. Use the on-disk file if present, else defaults.
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	env, err := httpclient.ResolveEnv(cfg, cli.Active.Sandbox, cli.Active.Live)
	if err != nil {
		return err
	}
	creds, src, err := auth.Load(cfg)
	if err != nil {
		return err
	}
	if src == auth.SourceNone {
		return errs.NewAuth(0, "no credentials — run 'dfseo init'")
	}

	// Cache key: category "_call" keeps these segregated from synthesized
	// endpoints so we can wipe them independently later. For GETs the parsed
	// body is nil, which cache.DeriveKey canonicalizes to "".
	cacheEnv := mapCallCacheEnv(env)
	key, err := cache.DeriveKey(cacheEnv, method, path, parsed)
	if err != nil {
		return err
	}

	store := activeStore // populated by root PersistentPreRunE (may be nil)

	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	if cli.Active.LogOff {
		ctx = logs.WithDisabled(ctx)
	}

	bypass := cli.Active.NoCache || store == nil
	if !bypass {
		if hit, ok, _ := store.Lookup(key, cacheEnv); ok {
			n, perr := emitPipeline(cmd, hit.Body)
			if perr != nil {
				return perr
			}
			activeLogger.Write(ctx, logs.Entry{
				TS:         time.Now().UTC(),
				Cmd:        "call " + path,
				Env:        string(env),
				Endpoint:   path,
				Cache:      logs.CacheHit,
				Credits:    0,
				LatencyMS:  0,
				StatusCode: 200,
				SizeBytes:  logs.SizeOf(hit.Body),
			})
			cli.RecordTelemetry(cli.Telemetry{
				CacheStatus: "hit",
				Age:         time.Since(hit.CachedAt),
				OutputBytes: n,
				Credits:     0,
			})
			return nil
		}
	}

	// Tag the outbound ctx so the http layer's emitted Entry reflects
	// bypass vs. miss honestly.
	state := logs.CacheMiss
	if bypass {
		state = logs.CacheBypass
	}
	ctx = httpclient.WithCacheState(ctx, state)

	// Issue the HTTP call. We send rawBody verbatim for POSTs — call does not
	// wrap payloads. For GETs we ignore the body (DataForSEO GETs are pure).
	client, err := httpclient.New(httpclient.Options{
		Env:     env,
		Creds:   creds,
		Verbose: cli.Active.Verbose,
		Logger:  activeLogger,
		Cmd:     "call " + path,
	})
	if err != nil {
		return err
	}

	var respBody []byte
	switch method {
	case "GET":
		respBody, _, err = client.Get(ctx, path, nil)
	case "POST":
		// We already validated rawBody as JSON; pass it through json.RawMessage
		// so httpclient.Post doesn't double-marshal. A nil/empty body becomes
		// a null payload; DataForSEO tolerates that for some endpoints.
		if len(rawBody) == 0 {
			respBody, _, err = client.Post(ctx, path, nil)
		} else {
			respBody, _, err = client.Post(ctx, path, json.RawMessage(rawBody))
		}
	}
	if err != nil {
		return err
	}

	// Cache put (same precedence as synthesized RunE).
	if !cli.Active.NoCache && store != nil {
		ttl := resolveCallTTL(cli.Active.CacheTTL, cfg)
		if ttl > 0 {
			_ = store.Put(key, cacheEnv, "_call", method, path, respBody, ttl, parsed)
		}
	}

	n, werr := emitPipeline(cmd, respBody)
	if werr != nil {
		return werr
	}
	status := "miss"
	if cli.Active.NoCache || store == nil {
		status = "off"
	}
	cli.RecordTelemetry(cli.Telemetry{
		CacheStatus: status,
		Age:         0,
		OutputBytes: n,
		Credits:     1,
	})
	return nil
}

// readCallBody returns the request body bytes. --body wins over --body-file
// (the mutex is checked earlier). Returns nil + nil when neither is set.
func readCallBody() ([]byte, error) {
	if callBody != "" {
		return []byte(callBody), nil
	}
	if callBodyFile != "" {
		data, err := os.ReadFile(callBodyFile)
		if err != nil {
			return nil, errs.NewUsage(fmt.Sprintf("read --body-file %q: %v", callBodyFile, err))
		}
		return data, nil
	}
	return nil, nil
}

// emitPipeline runs raw through pipeline.Run with the global flag set (no
// entry-specific default fields because `call` is schema-agnostic) and writes
// to stdout. Returns the number of stdout bytes for FR-017 telemetry.
func emitPipeline(cmd *cobra.Command, raw []byte) (int, error) {
	out, err := pipeline.Run(raw, pipeline.Options{
		Format:  cli.Active.Format,
		Filter:  cli.Active.Filter,
		Raw:     cli.Active.Raw,
		Limit:   cli.Active.Limit,
		Summary: cli.Active.Summary,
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

// mapCallCacheEnv mirrors registry.mapCacheEnv. We duplicate here rather than
// exporting the registry helper because call is in the main package and the
// mapping is a 3-line switch — exporting would invite divergence worries
// without buying anything.
func mapCallCacheEnv(env httpclient.Env) cache.Env {
	if env == httpclient.EnvSandbox {
		return cache.EnvSandbox
	}
	return cache.EnvLive
}

// resolveCallTTL picks the effective TTL for a cached call. Precedence
// matches the synthesizer: --cache-ttl > cfg.Cache.DefaultTTL > 24h.
// A flag value of 0 explicitly opts out of caching for this invocation.
func resolveCallTTL(flagTTL time.Duration, cfg *config.Config) time.Duration {
	if flagTTL != 0 {
		return flagTTL
	}
	if cfg != nil && cfg.Cache.DefaultTTL != "" {
		if d, err := time.ParseDuration(cfg.Cache.DefaultTTL); err == nil {
			return d
		}
	}
	return 24 * time.Hour
}
