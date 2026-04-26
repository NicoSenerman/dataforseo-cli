package httpclient_test

import (
	"bytes"
	"context"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KLIXPERT-io/dataforseo-cli/internal/auth"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/config"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/errs"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/httpclient"
)

// testCreds is a canonical pair used across tests — any non-empty pair works.
var testCreds = auth.Credentials{Login: "u", Password: "p"}

// newTestClient wires an httptest.Server to the production client surface.
// It disables backoff so retry tests run in milliseconds rather than seconds.
func newTestClient(t *testing.T, srvURL string, opts httpclient.Options) *httpclient.Client {
	t.Helper()
	if opts.Rand == nil {
		opts.Rand = rand.New(rand.NewSource(1)) // deterministic jitter
	}
	if (opts.Creds == auth.Credentials{}) {
		opts.Creds = testCreds
	}
	c, err := httpclient.NewForTest(srvURL, opts)
	if err != nil {
		t.Fatalf("NewForTest: %v", err)
	}
	c.DisableBackoff()
	return c
}

func TestGetHappyPath(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "wrong method", http.StatusMethodNotAllowed)
			return
		}
		if r.URL.Path != "/ping" {
			http.Error(w, "wrong path", http.StatusNotFound)
			return
		}
		user, pass, ok := r.BasicAuth()
		if !ok || user != testCreds.Login || pass != testCreds.Password {
			http.Error(w, "unauth", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status_code":20000,"ok":true}`))
	}))
	t.Cleanup(srv.Close)

	c := newTestClient(t, srv.URL, httpclient.Options{})
	body, status, err := c.Get(context.Background(), "ping", nil)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if status != http.StatusOK {
		t.Errorf("status = %d, want 200", status)
	}
	if !strings.Contains(string(body), `"status_code":20000`) {
		t.Errorf("unexpected body: %s", body)
	}
}

func TestGet5xxRetrySucceeds(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := atomic.AddInt32(&calls, 1)
		if n == 1 {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status_code":20000}`))
	}))
	t.Cleanup(srv.Close)

	c := newTestClient(t, srv.URL, httpclient.Options{MaxRetries: 3})
	_, status, err := c.Get(context.Background(), "ping", nil)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if status != http.StatusOK {
		t.Errorf("status = %d, want 200", status)
	}
	if got := atomic.LoadInt32(&calls); got != 2 {
		t.Errorf("call count = %d, want 2 (one retry)", got)
	}
}

func TestGet5xxRetryExhausted(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte(`{"status_code":50200,"status_message":"bad gateway"}`))
	}))
	t.Cleanup(srv.Close)

	c := newTestClient(t, srv.URL, httpclient.Options{MaxRetries: 3})
	_, _, err := c.Get(context.Background(), "ping", nil)
	if err == nil {
		t.Fatal("expected error after exhausted retries")
	}
	e, ok := errs.AsDfseoError(err)
	if !ok {
		t.Fatalf("expected *errs.Error, got %T: %v", err, err)
	}
	// 5xx resolves to KindAPI (or KindNetwork if the transport itself failed);
	// a real 5xx HTTP response is KindAPI per classifyHTTPError.
	if e.Kind != errs.KindAPI && e.Kind != errs.KindNetwork {
		t.Errorf("kind = %d, want KindAPI(3) or KindNetwork(6)", e.Kind)
	}
	if got := atomic.LoadInt32(&calls); got != 3 {
		t.Errorf("call count = %d, want 3 (initial + 2 retries)", got)
	}
}

func TestGet401ReturnsAuth(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"status_code":40101,"status_message":"bad creds"}`))
	}))
	t.Cleanup(srv.Close)

	c := newTestClient(t, srv.URL, httpclient.Options{})
	_, _, err := c.Get(context.Background(), "ping", nil)
	e, ok := errs.AsDfseoError(err)
	if !ok || e.Kind != errs.KindAuth {
		t.Fatalf("expected KindAuth, got %v", err)
	}
	if e.StatusCode != 40101 {
		t.Errorf("status_code = %d, want 40101 (parsed from body)", e.StatusCode)
	}
}

func TestGetNonDataForSEO4xx(t *testing.T) {
	// A plain 400 with no JSON envelope — simulates an edge proxy rejecting
	// the request before it reaches DataForSEO.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte("<html>Bad Request</html>"))
	}))
	t.Cleanup(srv.Close)

	c := newTestClient(t, srv.URL, httpclient.Options{})
	_, _, err := c.Get(context.Background(), "ping", nil)
	e, ok := errs.AsDfseoError(err)
	if !ok || e.Kind != errs.KindAPI {
		t.Fatalf("expected KindAPI, got %v", err)
	}
	// Fallback: httpStatus*100 = 40000, which triggers the 400-family hint.
	if e.StatusCode != 40000 {
		t.Errorf("status_code = %d, want 40000 (family fallback)", e.StatusCode)
	}
	if e.Hint == "" {
		t.Errorf("expected status-code-family hint, got empty")
	}
}

func TestGet4xxNotRetried(t *testing.T) {
	// 4xx must NOT be retried. We use a 429 (rate-limited) since that's the
	// most tempting "retryable-looking" 4xx — spec says still don't retry.
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	t.Cleanup(srv.Close)

	c := newTestClient(t, srv.URL, httpclient.Options{MaxRetries: 3})
	_, _, err := c.Get(context.Background(), "ping", nil)
	if err == nil {
		t.Fatal("expected error on 429")
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Errorf("call count = %d, want 1 (no retry on 4xx)", got)
	}
}

func TestVerboseRedactsAuthorization(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Set-Cookie", "session=supersecret")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status_code":20000}`))
	}))
	t.Cleanup(srv.Close)

	var buf bytes.Buffer
	c := newTestClient(t, srv.URL, httpclient.Options{
		Verbose: true,
		Stderr:  &buf,
		Creds:   auth.Credentials{Login: "alice@example.com", Password: "hunter2"},
	})
	_, _, err := c.Get(context.Background(), "ping", nil)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}

	out := buf.String()
	if !strings.Contains(out, "Basic <redacted>") {
		t.Errorf("verbose output missing literal 'Basic <redacted>':\n%s", out)
	}
	if strings.Contains(out, "hunter2") {
		t.Errorf("verbose output leaked password:\n%s", out)
	}
	// Base64 of "alice@example.com:hunter2" would also be a leak.
	if strings.Contains(out, "YWxpY2VAZXhhbXBsZS5jb206aHVudGVyMg==") {
		t.Errorf("verbose output leaked base64 basic-auth:\n%s", out)
	}
	// Set-Cookie in response headers must also be redacted.
	if strings.Contains(out, "supersecret") {
		t.Errorf("verbose output leaked Set-Cookie value:\n%s", out)
	}
	if !strings.Contains(out, "> GET /ping") {
		t.Errorf("verbose missing request line:\n%s", out)
	}
	if !strings.Contains(out, "< 200 OK") {
		t.Errorf("verbose missing response line:\n%s", out)
	}
}

func TestPostMarshalsJSON(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Content-Type") != "application/json" {
			http.Error(w, "wrong ctype", http.StatusBadRequest)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(raw), `"k":"v"`) {
			http.Error(w, "bad body", http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(srv.Close)

	c := newTestClient(t, srv.URL, httpclient.Options{})
	_, status, err := c.Post(context.Background(), "ping", map[string]string{"k": "v"})
	if err != nil {
		t.Fatalf("Post: %v", err)
	}
	if status != http.StatusOK {
		t.Errorf("status = %d, want 200", status)
	}
}

func TestMissingCredsReturnsAuth(t *testing.T) {
	// Deliberately don't set creds — we expect NewAuth from the do() method.
	c, err := httpclient.New(httpclient.Options{Env: httpclient.EnvSandbox})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	_, _, err = c.Get(context.Background(), "ping", nil)
	e, ok := errs.AsDfseoError(err)
	if !ok || e.Kind != errs.KindAuth {
		t.Fatalf("expected KindAuth, got %v", err)
	}
}

func TestResolveEnv(t *testing.T) {
	cases := []struct {
		name    string
		cfg     *config.Config
		sandbox bool
		live    bool
		want    httpclient.Env
		wantErr bool
	}{
		{"both flags is usage error", &config.Config{DefaultEnv: "live"}, true, true, "", true},
		{"sandbox flag wins", &config.Config{DefaultEnv: "live"}, true, false, httpclient.EnvSandbox, false},
		{"live flag wins over sandbox default", &config.Config{DefaultEnv: "sandbox"}, false, true, httpclient.EnvLive, false},
		{"config default sandbox", &config.Config{DefaultEnv: "sandbox"}, false, false, httpclient.EnvSandbox, false},
		{"config default live", &config.Config{DefaultEnv: "live"}, false, false, httpclient.EnvLive, false},
		{"empty config defaults to live", &config.Config{}, false, false, httpclient.EnvLive, false},
		{"nil config defaults to live", nil, false, false, httpclient.EnvLive, false},
		{"invalid default_env", &config.Config{DefaultEnv: "prod"}, false, false, "", true},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			got, err := httpclient.ResolveEnv(tc.cfg, tc.sandbox, tc.live)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got env=%s", got)
				}
				if _, ok := errs.AsDfseoError(err); !ok {
					t.Errorf("expected *errs.Error, got %T", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if got != tc.want {
				t.Errorf("env = %s, want %s", got, tc.want)
			}
		})
	}
}

func TestBaseURLReflectsEnv(t *testing.T) {
	live, err := httpclient.New(httpclient.Options{Env: httpclient.EnvLive, Creds: testCreds})
	if err != nil {
		t.Fatalf("New live: %v", err)
	}
	if !strings.HasSuffix(live.BaseURL(), "/v3/") || !strings.Contains(live.BaseURL(), "api.dataforseo.com") {
		t.Errorf("live BaseURL = %s", live.BaseURL())
	}
	sb, err := httpclient.New(httpclient.Options{Env: httpclient.EnvSandbox, Creds: testCreds})
	if err != nil {
		t.Fatalf("New sandbox: %v", err)
	}
	if !strings.Contains(sb.BaseURL(), "sandbox.dataforseo.com") {
		t.Errorf("sandbox BaseURL = %s", sb.BaseURL())
	}
}

func TestContextCancelDuringRetry(t *testing.T) {
	// Server always 500s; a cancelled context should abort mid-backoff.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)

	// Use a real (non-zero) backoff so we can actually cancel during the sleep.
	c, err := httpclient.NewForTest(srv.URL, httpclient.Options{
		Creds:      testCreds,
		MaxRetries: 3,
		Rand:       rand.New(rand.NewSource(1)),
	})
	if err != nil {
		t.Fatalf("NewForTest: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	// Cancel after the first request completes but during the first backoff.
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()
	_, _, err = c.Get(ctx, "ping", nil)
	if err == nil {
		t.Fatal("expected error after cancel")
	}
}
