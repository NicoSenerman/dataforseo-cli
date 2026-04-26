package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KLIXPERT-io/dataforseo-cli/internal/auth"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/cli"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/httpclient"
)

// normalizeAuthStatus collapses the tabwriter padding ("source:    env") down
// to a single space ("source: env") so substring assertions stay readable.
// We deliberately avoid asserting on the exact tabwriter output because the
// padding width depends on every line in the block — adding a new key would
// otherwise break unrelated tests.
var authStatusPad = regexp.MustCompile(`:[ \t]+`)

func normalizeAuthStatus(s string) string {
	return authStatusPad.ReplaceAllString(s, ": ")
}

// TestAuthStatus_RedactLogin covers the redaction rules at every common shape.
// The function is the only public-ish surface of FR-009 that's pure, so it
// gets a table here even though the wider auth status flow has its own test.
func TestAuthStatus_RedactLogin(t *testing.T) {
	cases := []struct {
		in, want string
	}{
		{"", "(none)"},
		{"flo@codeline.co", "fl***@codeline.co"},
		{"a@b.co", "a***@b.co"},
		{"localonly", "lo***"},
		{"ab", "ab***"},
	}
	for _, c := range cases {
		got := redactLogin(c.in)
		if got != c.want {
			t.Errorf("redactLogin(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// TestAuthStatus_FormatBalance verifies the JSON-shape parser. We accept three
// numeric encodings (float, int, json.Number) because Go's json package has
// historically been generous about which one falls out of unmarshalling.
func TestAuthStatus_FormatBalance(t *testing.T) {
	good := []byte(`{"status_code":20000,"tasks":[{"status_code":20000,"result":[{"money":{"balance":42.5}}]}]}`)
	if got := formatBalance(good); got != "$42.50 remaining" {
		t.Errorf("good balance = %q, want $42.50 remaining", got)
	}

	missing := []byte(`{"tasks":[{"result":[{}]}]}`)
	if got := formatBalance(missing); got != "unknown" {
		t.Errorf("missing balance = %q, want unknown", got)
	}

	noTasks := []byte(`{"status_code":20000,"tasks":[]}`)
	if got := formatBalance(noTasks); got != "unknown" {
		t.Errorf("noTasks = %q, want unknown", got)
	}

	garbage := []byte(`{not json`)
	if got := formatBalance(garbage); got != "unknown" {
		t.Errorf("garbage = %q, want unknown", got)
	}
}

// TestAuthStatus_RenderEndToEnd drives the runAuthStatus path with an injected
// fetcher, asserting the four-line block is rendered with redacted login and
// the parsed balance. The test also flips the in-memory cache: a second call
// inside the same process must NOT increment the fetch counter.
func TestAuthStatus_RenderEndToEnd(t *testing.T) {
	resetAuthStatusCacheForTest()
	defer resetAuthStatusCacheForTest()

	// Provide creds via env so auth.Load reports SourceEnv (no keychain).
	t.Setenv(auth.EnvLogin, "flo@codeline.co")
	t.Setenv(auth.EnvPassword, "shh")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir()) // isolated config dir

	resetCLIGlobalsForTest()
	cli.Active.Sandbox = false
	cli.Active.Live = true

	var hits atomic.Int64
	authStatusFetcher = func(_ context.Context, _ httpclient.Env, _ httpclient.Credentials) ([]byte, error) {
		hits.Add(1)
		return json.Marshal(map[string]any{
			"status_code": 20000,
			"tasks": []any{map[string]any{
				"status_code": 20000,
				"result": []any{map[string]any{
					"money": map[string]any{"balance": 12.34},
				}},
			}},
		})
	}
	defer func() { authStatusFetcher = nil }()

	var out bytes.Buffer
	authStatusCmd.SetOut(&out)
	authStatusCmd.SetErr(&out)
	authStatusCmd.SetContext(context.Background())
	if err := runAuthStatus(authStatusCmd, nil); err != nil {
		t.Fatalf("runAuthStatus: %v", err)
	}

	body := normalizeAuthStatus(out.String())
	for _, want := range []string{
		"source: env",
		"login: fl***@codeline.co",
		"balance: $12.34 remaining",
		"spec_commit:",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q in:\n%s", want, body)
		}
	}
	if hits.Load() != 1 {
		t.Fatalf("expected 1 fetch on first call, got %d", hits.Load())
	}

	// Second call within the 30s window — should hit the in-memory cache.
	out.Reset()
	if err := runAuthStatus(authStatusCmd, nil); err != nil {
		t.Fatalf("runAuthStatus 2nd: %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("expected cached read (still 1 fetch), got %d", hits.Load())
	}
	if !strings.Contains(out.String(), "$12.34 remaining") {
		t.Fatalf("expected cached body to render, got:\n%s", out.String())
	}

	// After the cache window passes, a fresh fetch happens.
	authStatusClock = func() time.Time { return time.Now().Add(2 * authStatusCacheTTL) }
	defer func() { authStatusClock = time.Now }()
	out.Reset()
	if err := runAuthStatus(authStatusCmd, nil); err != nil {
		t.Fatalf("runAuthStatus after-ttl: %v", err)
	}
	if hits.Load() != 2 {
		t.Fatalf("expected refetch after TTL, got %d hits", hits.Load())
	}
}

// TestAuthStatus_NoCredentials renders the four-line block with source=none
// when neither env nor keychain has credentials. The fetcher must NOT fire
// in this branch — there's nothing to authenticate.
//
// Keychain isolation: we point KeychainRef at a unique-per-run namespace by
// writing a custom config.json so the host machine's real keychain (which on
// dev boxes likely contains a "dfseo" entry) doesn't accidentally satisfy the
// lookup.
func TestAuthStatus_NoCredentials(t *testing.T) {
	resetAuthStatusCacheForTest()
	defer resetAuthStatusCacheForTest()

	t.Setenv(auth.EnvLogin, "")
	t.Setenv(auth.EnvPassword, "")
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", tmp)
	// Write a config.json that points at a keychain ref that cannot exist on
	// any real machine so auth.Load deterministically returns SourceNone.
	cfgDir := tmp + "/dfseo"
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	cfgJSON := `{"version":1,"keychain_ref":"dfseo-unit-test-no-such-ref-xyz","credentials_ref_email_key":"login","credentials_ref_pass_key":"password","default_env":"live","cache":{"default_ttl":"24h"}}`
	if err := os.WriteFile(cfgDir+"/config.json", []byte(cfgJSON), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	resetCLIGlobalsForTest()

	var hits atomic.Int64
	authStatusFetcher = func(_ context.Context, _ httpclient.Env, _ httpclient.Credentials) ([]byte, error) {
		hits.Add(1)
		return nil, nil
	}
	defer func() { authStatusFetcher = nil }()

	var out bytes.Buffer
	authStatusCmd.SetOut(&out)
	authStatusCmd.SetErr(&out)
	authStatusCmd.SetContext(context.Background())
	if err := runAuthStatus(authStatusCmd, nil); err != nil {
		// Auth.Load returns NewAuth when nothing is configured; runAuthStatus
		// tolerates that by rendering source=none. If the implementation
		// changes to surface the error, this test will catch it loudly.
		t.Fatalf("runAuthStatus: %v", err)
	}

	body := normalizeAuthStatus(out.String())
	if !strings.Contains(body, "source: none") {
		t.Fatalf("expected source: none, got: %s", body)
	}
	if !strings.Contains(body, "login: (none)") {
		t.Fatalf("expected login: (none), got: %s", body)
	}
	if !strings.Contains(body, "balance: unknown") {
		t.Fatalf("expected balance: unknown, got: %s", body)
	}
	if hits.Load() != 0 {
		t.Fatalf("fetcher must not fire without creds, got %d hits", hits.Load())
	}
}
