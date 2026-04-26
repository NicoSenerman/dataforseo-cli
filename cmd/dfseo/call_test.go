package main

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
	"github.com/KLIXPERT-io/dataforseo-cli/internal/cache"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/cli"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/config"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/httpclient"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/logs"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/registry"
	"github.com/spf13/cobra"
)

// TestCall_BodyFlagMutex verifies --body and --body-file cannot both be set.
func TestCall_BodyFlagMutex(t *testing.T) {
	resetCallFlags()
	callBody = `{"x": 1}`
	callBodyFile = "/tmp/anything"
	err := runCall(callCmd, []string{"appendix/user_data"})
	if err == nil || !strings.Contains(err.Error(), "mutually exclusive") {
		t.Fatalf("want mutex error, got %v", err)
	}
}

// TestCall_InvalidMethod rejects anything but GET/POST.
func TestCall_InvalidMethod(t *testing.T) {
	resetCallFlags()
	callMethod = "DELETE"
	err := runCall(callCmd, []string{"appendix/user_data"})
	if err == nil || !strings.Contains(err.Error(), "method") {
		t.Fatalf("want method error, got %v", err)
	}
}

// TestCall_InvalidBodyJSON fails fast with a NewUsage error before any network
// round-trip is attempted.
func TestCall_InvalidBodyJSON(t *testing.T) {
	resetCallFlags()
	callBody = `{not json`
	err := runCall(callCmd, []string{"appendix/user_data"})
	if err == nil || !strings.Contains(err.Error(), "valid JSON") {
		t.Fatalf("want json error, got %v", err)
	}
}

// TestCall_LeadingSlashPath enforces the same /v3 safety the transport does,
// but surfaces the error earlier for a clearer message.
func TestCall_LeadingSlashPath(t *testing.T) {
	resetCallFlags()
	err := runCall(callCmd, []string{"/appendix/user_data"})
	if err == nil || !strings.Contains(err.Error(), "must not start with") {
		t.Fatalf("want leading-slash error, got %v", err)
	}
}

// TestCallLikeFlow_CacheMissThenHit exercises the shared caching path that
// both `call` and synthesized commands rely on. We drive it through the
// registry synthesizer because that's the clean injection point (Deps.NewClient
// can point at an httptest server without an env-var side door). Semantically
// identical to what `dfseo call` does end-to-end.
func TestCallLikeFlow_CacheMissThenHit(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", tmp)
	t.Setenv(auth.EnvLogin, "test-login")
	t.Setenv(auth.EnvPassword, "test-pass")

	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status_code":    20000,
			"status_message": "ok",
			"tasks": []any{
				map[string]any{"result": []any{map[string]any{"foo": "bar"}}},
			},
		})
	}))
	defer srv.Close()

	reg := &registry.Registry{Entries: []registry.Entry{{
		Category:    "t",
		Subcommand:  []string{"echo"},
		Path:        "appendix/user_data",
		Method:      "GET",
		Mode:        "live",
		Description: "test echo",
	}}}

	store, err := cache.New(cache.Options{Root: filepath.Join(tmp, "dfseo")})
	if err != nil {
		t.Fatalf("cache.New: %v", err)
	}

	resetCLIGlobalsForTest()

	factory := func(_ httpclient.Env, creds httpclient.Credentials, _ string, _ logs.Writer) (*httpclient.Client, error) {
		return httpclient.New(httpclient.Options{BaseURL: srv.URL, Creds: creds})
	}

	deps := registry.Deps{
		Cfg:       config.Default(),
		Store:     store,
		Globals:   cli.Active,
		NewClient: factory,
	}

	root := &cobra.Command{Use: "dfseo"}
	if err := registry.Install(root, reg, deps); err != nil {
		t.Fatalf("Install: %v", err)
	}
	leaf := findCobra(t, root, []string{"t", "echo"})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	leaf.SetContext(ctx)

	var buf bytes.Buffer
	leaf.SetOut(&buf)
	if err := leaf.RunE(leaf, nil); err != nil {
		t.Fatalf("first invocation: %v", err)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("expected 1 HTTP hit after first call, got %d", got)
	}

	// Second invocation should serve from cache → zero extra network hits.
	buf.Reset()
	if err := leaf.RunE(leaf, nil); err != nil {
		t.Fatalf("second invocation: %v", err)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("expected cache hit (still 1 HTTP hit), got %d", got)
	}

	// --no-cache bypasses the read → forces a fresh HTTP round-trip.
	cli.Active.NoCache = true
	buf.Reset()
	if err := leaf.RunE(leaf, nil); err != nil {
		t.Fatalf("third invocation: %v", err)
	}
	if got := hits.Load(); got != 2 {
		t.Fatalf("expected fresh HTTP on --no-cache, got %d total hits", got)
	}
}

// ---- helpers ----------------------------------------------------------------

func resetCallFlags() {
	callMethod = "POST"
	callBody = ""
	callBodyFile = ""
}

func resetCLIGlobalsForTest() {
	cli.Active.Format = "json"
	cli.Active.Filter = ""
	cli.Active.Raw = false
	cli.Active.Limit = 0
	cli.Active.Summary = false
	cli.Active.NoCache = false
	cli.Active.CacheTTL = time.Hour
	cli.Active.Sandbox = false
	cli.Active.Live = true // force live branch regardless of cfg
	cli.Active.Verbose = false
}

func findCobra(t *testing.T, root *cobra.Command, path []string) *cobra.Command {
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
			t.Fatalf("missing segment %q", seg)
		}
		cur = next
	}
	return cur
}
