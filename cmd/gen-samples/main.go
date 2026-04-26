// Command gen-samples populates `response_sample` fields on registry
// entries (FR-033, FR-034). It walks /registry/*.yaml and, for each entry
// whose response_sample is empty, fills it from one of two sources:
//
//  1. (Optional, off by default) a live sandbox call against the
//     DataForSEO sandbox environment when --sandbox is passed AND the
//     DFSEO_LOGIN / DFSEO_PASSWORD env vars are set. We deliberately ship
//     this branch inert by default so a CI/CD invocation that misses
//     credentials doesn't silently no-op (the runner reports a per-file
//     "from_live=N" count so a maintainer can verify the path actually ran).
//  2. The OpenAPI spec at testdata/openapi/openapi_specification.yaml — we
//     extract `responses[200].content[application/json].schema.example` if
//     present, otherwise generate a structural stub from the schema.
//
// Curated samples (anything already non-empty in the YAML, or any entry
// declaring `response_sample_ref`) are left untouched — we never overwrite
// hand-authored content. The rewrite is atomic per file.
//
// Flags:
//
//	--registry  <dir>    Source directory of /registry/*.yaml files.
//	                      Default: registry/
//	--out-dir   <dir>    Where rewritten files land. Default: same as
//	                      --registry (in-place refresh).
//	--spec      <path>   OpenAPI spec source (path or URL). Default:
//	                      testdata/openapi/openapi_specification.yaml
//	--sandbox            Enable the live-sandbox path. Off by default.
//	--dry-run            Print per-file would-be counts without writing.
//	--timeout   <dur>    HTTP timeout for spec fetch + sandbox calls. Default 60s.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/KLIXPERT-io/dataforseo-cli/internal/openapigen"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/registry"
)

func main() {
	var (
		regDir  = flag.String("registry", "registry", "Registry directory to read from")
		outDir  = flag.String("out-dir", "", "Output directory (default: same as --registry)")
		spec    = flag.String("spec", "testdata/openapi/openapi_specification.yaml", "OpenAPI spec path or URL")
		sandbox = flag.Bool("sandbox", false, "Enable sandbox.dataforseo.com calls (requires DFSEO_LOGIN/DFSEO_PASSWORD)")
		dryRun  = flag.Bool("dry-run", false, "Print changes without writing")
		timeout = flag.Duration("timeout", 60*time.Second, "HTTP fetch timeout")
	)
	flag.Usage = func() {
		fmt.Fprintln(flag.CommandLine.Output(), "Usage: gen-samples [flags]")
		fmt.Fprintln(flag.CommandLine.Output(), "")
		fmt.Fprintln(flag.CommandLine.Output(), "Populate response_sample fields on registry entries from sandbox or OpenAPI.")
		fmt.Fprintln(flag.CommandLine.Output(), "")
		fmt.Fprintln(flag.CommandLine.Output(), "Flags:")
		flag.PrintDefaults()
	}
	flag.Parse()

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	if *outDir == "" {
		*outDir = *regDir
	}

	opts := openapigen.SamplesOptions{
		RegistryDir: *regDir,
		OutDir:      *outDir,
		Spec:        *spec,
		Sandbox:     *sandbox,
		DryRun:      *dryRun,
		Stdout:      os.Stdout,
		Stderr:      os.Stderr,
		HTTPClient:  &http.Client{Timeout: *timeout},
	}
	// Wire the sandbox fetcher only when the user opted in AND credentials
	// are present. Either condition false means we leave the fetcher nil,
	// which the runner treats as "skip the live branch entirely". This
	// matches the PRD constraint: implement the path but don't actually
	// call the sandbox in this worktree.
	if *sandbox && os.Getenv("DFSEO_LOGIN") != "" && os.Getenv("DFSEO_PASSWORD") != "" {
		opts.SandboxFetcher = sandboxFetcher(*timeout)
	} else if *sandbox {
		fmt.Fprintln(os.Stderr,
			"gen-samples: --sandbox set but DFSEO_LOGIN/DFSEO_PASSWORD missing; skipping live calls")
	}

	if _, err := openapigen.RunSamples(ctx, opts); err != nil {
		fmt.Fprintln(os.Stderr, "gen-samples: error:", err)
		os.Exit(1)
	}
}

// sandboxFetcher returns the production sandbox fetcher. It's a thin shim
// over the standard library's http.Client + basic auth so the openapigen
// package stays free of the cli's auth/httpclient internals (those live in
// internal/httpclient and pull in heavier deps; gen-samples is a CLI tool,
// not part of the runtime binary).
//
// NB: this branch is deliberately not invoked in this worktree (no creds
// expected). It's wired so a maintainer can run `--sandbox` locally to
// record real responses; the test suite covers it via SandboxFetcher
// injection instead.
func sandboxFetcher(timeout time.Duration) func(ctx context.Context, e registry.Entry) ([]byte, error) {
	const sandboxBase = "https://sandbox.dataforseo.com"
	client := &http.Client{Timeout: timeout}
	login := os.Getenv("DFSEO_LOGIN")
	password := os.Getenv("DFSEO_PASSWORD")

	return func(ctx context.Context, e registry.Entry) ([]byte, error) {
		// Build minimal request body from the entry's defaults. POST endpoints
		// expect an array of one task; GET endpoints have nothing to send.
		// We deliberately keep this simple — a maintainer running --sandbox
		// is exercising the happy path against well-known endpoints, so
		// missing-required-flag handling can fall out naturally as a 4xx
		// the runner logs and treats as "no sample".
		method := e.Method
		url := sandboxBase + "/v3/" + e.Path
		var body io.Reader
		if method == "POST" {
			b := []byte("[]")
			if len(e.Defaults) > 0 {
				encoded, err := json.Marshal([]any{e.Defaults})
				if err != nil {
					return nil, err
				}
				b = encoded
			}
			body = strings.NewReader(string(b))
		}
		req, err := http.NewRequestWithContext(ctx, method, url, body)
		if err != nil {
			return nil, err
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		req.SetBasicAuth(login, password)

		resp, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		if resp.StatusCode/100 != 2 {
			return nil, fmt.Errorf("sandbox %s %s: HTTP %d", method, url, resp.StatusCode)
		}
		return io.ReadAll(resp.Body)
	}
}
