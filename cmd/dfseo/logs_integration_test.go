package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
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

// captureLogger collects every Entry written to it. Mutex-guarded because
// a future change might run multiple http calls under a single ctx.
type captureLogger struct {
	mu      sync.Mutex
	entries []logs.Entry
}

func (c *captureLogger) Write(_ context.Context, e logs.Entry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries = append(c.entries, e)
}

func (c *captureLogger) snapshot() []logs.Entry {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]logs.Entry, len(c.entries))
	copy(out, c.entries)
	return out
}

// TestSynthLogger_MissThenHitThenBypass exercises the full FR-041 cache-state
// surfacing path. Three invocations of the same synthesized command should
// produce three Entry rows with cache=miss, cache=hit, cache=bypass.
func TestSynthLogger_MissThenHitThenBypass(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", tmp)
	t.Setenv(auth.EnvLogin, "u")
	t.Setenv(auth.EnvPassword, "p")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status_code": 20000, "cost": 0.0042,
			"tasks": []any{map[string]any{"result": []any{map[string]any{"k": "v"}}}},
		})
	}))
	defer srv.Close()

	store, err := cache.New(cache.Options{Root: filepath.Join(tmp, "dfseo")})
	if err != nil {
		t.Fatalf("cache.New: %v", err)
	}

	resetCLIGlobalsForTest()

	cap := &captureLogger{}
	factory := func(_ httpclient.Env, creds httpclient.Credentials, cmdPath string, l logs.Writer) (*httpclient.Client, error) {
		return httpclient.New(httpclient.Options{
			BaseURL: srv.URL, Creds: creds, Logger: l, Cmd: cmdPath,
		})
	}

	reg := &registry.Registry{Entries: []registry.Entry{{
		Category:    "t",
		Subcommand:  []string{"echo"},
		Path:        "appendix/user_data",
		Method:      "GET",
		Mode:        "live",
		Description: "test echo",
	}}}

	deps := registry.Deps{
		Cfg:       config.Default(),
		Store:     store,
		Globals:   cli.Active,
		NewClient: factory,
		Logger:    cap,
	}

	root := &cobra.Command{Use: "dfseo"}
	if err := registry.Install(root, reg, deps); err != nil {
		t.Fatalf("Install: %v", err)
	}
	leaf := findCobra(t, root, []string{"t", "echo"})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	leaf.SetContext(ctx)

	// 1. Cache miss → http hit, log entry from the http layer.
	var buf bytes.Buffer
	leaf.SetOut(&buf)
	if err := leaf.RunE(leaf, nil); err != nil {
		t.Fatalf("first: %v", err)
	}
	// 2. Cache hit → log entry from synthesizer layer.
	buf.Reset()
	if err := leaf.RunE(leaf, nil); err != nil {
		t.Fatalf("second: %v", err)
	}
	// 3. Bypass via --no-cache.
	cli.Active.NoCache = true
	buf.Reset()
	if err := leaf.RunE(leaf, nil); err != nil {
		t.Fatalf("third: %v", err)
	}

	got := cap.snapshot()
	if len(got) != 3 {
		t.Fatalf("expected 3 log entries, got %d: %+v", len(got), got)
	}

	wants := []struct {
		cache  logs.CacheState
		status int
	}{
		{logs.CacheMiss, 200},
		{logs.CacheHit, 200},
		{logs.CacheBypass, 200},
	}
	for i, w := range wants {
		if got[i].Cache != w.cache {
			t.Errorf("entries[%d].Cache = %q, want %q", i, got[i].Cache, w.cache)
		}
		if got[i].StatusCode != w.status {
			t.Errorf("entries[%d].StatusCode = %d, want %d", i, got[i].StatusCode, w.status)
		}
		if got[i].Cmd != "t echo" {
			t.Errorf("entries[%d].Cmd = %q, want %q", i, got[i].Cmd, "t echo")
		}
		if got[i].Endpoint != "appendix/user_data" {
			t.Errorf("entries[%d].Endpoint = %q, want %q", i, got[i].Endpoint, "appendix/user_data")
		}
	}
	// Network-touching rows should carry a non-zero credit cost (parsed
	// from the fake's "cost":0.0042).
	if got[0].Credits == 0 || got[2].Credits == 0 {
		t.Errorf("expected non-zero credits on network rows: %+v", got)
	}
	if got[1].Credits != 0 {
		t.Errorf("cache-hit row should have 0 credits, got %v", got[1].Credits)
	}
}

// TestSynthLogger_LogOffSuppresses verifies the global --log-off (LogOff)
// disables emissions even when the writer is a real file.
func TestSynthLogger_LogOffSuppresses(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", tmp)
	t.Setenv(auth.EnvLogin, "u")
	t.Setenv(auth.EnvPassword, "p")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status_code": 20000, "cost": 0.001,
			"tasks": []any{map[string]any{"result": []any{}}},
		})
	}))
	defer srv.Close()

	store, _ := cache.New(cache.Options{Root: filepath.Join(tmp, "dfseo")})
	resetCLIGlobalsForTest()
	cli.Active.LogOff = true // disabled for this run

	w, err := logs.NewIn(filepath.Join(tmp, "logdir"))
	if err != nil {
		t.Fatal(err)
	}
	factory := func(_ httpclient.Env, creds httpclient.Credentials, cmdPath string, l logs.Writer) (*httpclient.Client, error) {
		return httpclient.New(httpclient.Options{BaseURL: srv.URL, Creds: creds, Logger: l, Cmd: cmdPath})
	}
	reg := &registry.Registry{Entries: []registry.Entry{{
		Category: "t", Subcommand: []string{"echo"},
		Path: "appendix/user_data", Method: "GET", Mode: "live",
		Description: "x",
	}}}
	deps := registry.Deps{
		Cfg: config.Default(), Store: store, Globals: cli.Active,
		NewClient: factory, Logger: w,
	}
	root := &cobra.Command{Use: "dfseo"}
	if err := registry.Install(root, reg, deps); err != nil {
		t.Fatal(err)
	}
	leaf := findCobra(t, root, []string{"t", "echo"})
	leaf.SetContext(context.Background())
	var buf bytes.Buffer
	leaf.SetOut(&buf)
	if err := leaf.RunE(leaf, nil); err != nil {
		t.Fatalf("invoke: %v", err)
	}

	// Active log file should not exist — LogOff suppresses every write.
	files := w.ListFiles()
	if len(files) != 0 {
		t.Errorf("expected 0 log files with --log-off, got %v", files)
	}
}
