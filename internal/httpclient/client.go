// Package httpclient is the shared DataForSEO v3 HTTP client.
//
// It centralizes base-URL routing (FR-047), HTTP Basic auth, exponential-
// backoff retry on transient failures, and redacted verbose logging (FR-040).
// All errors returned are *errs.Error so callers can rely on the structured
// error model (FR-044/FR-045).
package httpclient

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/KLIXPERT-io/dataforseo-cli/internal/config"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/errs"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/logs"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/version"
)

// Credentials carries an HTTP-Basic login pair. Defined here (rather than
// importing internal/auth) to avoid an import cycle: auth.Verify will depend
// on httpclient, and httpclient needs a creds type for SetBasicAuth.
// The auth package re-exports this via Credentials so cmd-layer code
// can stay auth-flavored.
type Credentials struct {
	Login    string
	Password string
}

// Env selects the DataForSEO base URL.
type Env string

// Env values.
const (
	EnvLive    Env = "live"
	EnvSandbox Env = "sandbox"
)

// Base URLs per FR-047. Trailing slash is mandatory so url.ResolveReference
// treats the v3 path as the root (otherwise "/v3" gets stripped on join).
const (
	baseURLLive    = "https://api.dataforseo.com/v3/"
	baseURLSandbox = "https://sandbox.dataforseo.com/v3/"
)

// Default tuning knobs. PRD NFR: latency cap + 100ms p95; 30s is a safety net.
const (
	defaultTimeout    = 30 * time.Second
	defaultMaxRetries = 3
	bodyPreviewLimit  = 2048 // verbose truncation threshold
)

// Options are passed to New(). Zero values use sane defaults.
type Options struct {
	// Env selects live or sandbox. If empty, defaults to EnvLive.
	Env Env
	// BaseURL, when non-empty, overrides the env-derived base URL. This exists
	// so auth.Verify (and future `dfseo call --base-url`) can point the shared
	// transport stack at an arbitrary host without bypassing retry/verbose.
	// A trailing slash is required for path resolution to work; it's appended
	// automatically if missing.
	BaseURL string
	// Creds holds HTTP-Basic credentials. May be zero — call-time methods will
	// return *errs.NewAuth rather than failing in New.
	Creds Credentials
	// Verbose enables redacted request/response dumps to Stderr (FR-040).
	Verbose bool
	// Timeout caps the http.Client's per-request wall time. Defaults to 30s.
	Timeout time.Duration
	// MaxRetries caps total attempts (1 + retries). Defaults to 3.
	MaxRetries int
	// UserAgent overrides the default "dfseo/<version>" header.
	UserAgent string
	// Stderr receives verbose output. Defaults to os.Stderr.
	Stderr io.Writer
	// Clock is a test hook; production uses time.Now.
	Clock func() time.Time
	// Rand is a test hook for deterministic jitter. Defaults to time-seeded.
	Rand *rand.Rand
	// Logger receives one Entry per HTTP completion (FR-041). Nil → no
	// logging. The cache state of each entry is read from the request
	// ctx via WithCacheState.
	Logger logs.Writer
	// Cmd is the cobra command path (e.g. "serp google organic live")
	// stamped onto every Entry so logs key on the user-facing surface
	// rather than the v3 sub-path. Optional; defaults to empty.
	Cmd string
}

// Client is the shared HTTP client for DataForSEO calls.
type Client struct {
	httpClient *http.Client
	baseURL    *url.URL
	env        Env
	creds      Credentials
	userAgent  string
	maxRetries int

	verbose bool
	stderr  io.Writer

	clock     func() time.Time
	rng       *rand.Rand
	noBackoff bool // test-only: skip sleeps between retries

	logger logs.Writer
	cmd    string
}

// New constructs a Client. Validates env. Does NOT validate Creds — call sites
// return *errs.NewAuth so that pre-auth commands (e.g. `dfseo --help`) can
// construct a client without error.
func New(opts Options) (*Client, error) {
	env := opts.Env
	if env == "" {
		env = EnvLive
	}

	var rawBase string
	switch {
	case opts.BaseURL != "":
		rawBase = opts.BaseURL
	case env == EnvLive:
		rawBase = baseURLLive
	case env == EnvSandbox:
		rawBase = baseURLSandbox
	default:
		return nil, errs.NewUsage(fmt.Sprintf("unknown env %q (want live|sandbox)", string(env)))
	}

	base, err := url.Parse(rawBase)
	if err != nil {
		return nil, errs.NewUsage(fmt.Sprintf("invalid base URL %q: %v", rawBase, err))
	}
	// url.ResolveReference drops the last path segment when the base has no
	// trailing slash. For a DataForSEO host that must expose /v3/..., enforce
	// a trailing slash so ResolveReference appends cleanly.
	if !strings.HasSuffix(base.Path, "/") {
		base.Path += "/"
	}

	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = defaultTimeout
	}

	maxRetries := opts.MaxRetries
	if maxRetries <= 0 {
		maxRetries = defaultMaxRetries
	}

	ua := opts.UserAgent
	if ua == "" {
		ua = "dfseo/" + version.Version
	}

	stderr := opts.Stderr
	if stderr == nil {
		stderr = os.Stderr
	}

	clock := opts.Clock
	if clock == nil {
		clock = time.Now
	}

	rng := opts.Rand
	if rng == nil {
		// Not cryptographic — just jitter. Seed with the clock.
		rng = rand.New(rand.NewSource(clock().UnixNano()))
	}

	hc := &http.Client{Timeout: timeout}

	logger := opts.Logger
	if logger == nil {
		// Default to a no-op so call sites never have to nil-check.
		logger = logs.NoopWriter{}
	}

	return &Client{
		httpClient: hc,
		baseURL:    base,
		env:        env,
		creds:      opts.Creds,
		userAgent:  ua,
		maxRetries: maxRetries,
		verbose:    opts.Verbose,
		stderr:     stderr,
		clock:      clock,
		rng:        rng,
		logger:     logger,
		cmd:        opts.Cmd,
	}, nil
}

// BaseURL returns the resolved base URL (with trailing slash preserved).
func (c *Client) BaseURL() string {
	return c.baseURL.String()
}

// Env returns the active environment.
func (c *Client) Env() Env {
	return c.env
}

// Get issues a GET with optional query values. path is a v3 sub-path without
// a leading slash (e.g. "appendix/user_data").
func (c *Client) Get(ctx context.Context, path string, query url.Values) ([]byte, int, error) {
	u, err := c.resolvePath(path)
	if err != nil {
		return nil, 0, err
	}
	if len(query) > 0 {
		u.RawQuery = query.Encode()
	}
	return c.do(ctx, http.MethodGet, u, nil)
}

// Post issues a POST with a JSON-serialized body. A nil body sends no payload.
func (c *Client) Post(ctx context.Context, path string, body any) ([]byte, int, error) {
	u, err := c.resolvePath(path)
	if err != nil {
		return nil, 0, err
	}

	var payload []byte
	if body != nil {
		payload, err = json.Marshal(body)
		if err != nil {
			return nil, 0, errs.NewUsage(fmt.Sprintf("marshal body: %v", err))
		}
	}
	return c.do(ctx, http.MethodPost, u, payload)
}

// resolvePath joins c.baseURL with a v3 sub-path. Leading slashes in path are
// rejected because they would reset the path to the host root, dropping /v3.
func (c *Client) resolvePath(path string) (*url.URL, error) {
	if strings.HasPrefix(path, "/") {
		return nil, errs.NewUsage(fmt.Sprintf(
			"path %q must not start with '/' (base URL already includes /v3/)", path))
	}
	ref, err := url.Parse(path)
	if err != nil {
		return nil, errs.NewUsage(fmt.Sprintf("invalid path %q: %v", path, err))
	}
	return c.baseURL.ResolveReference(ref), nil
}

// do executes method+u with optional body, applying auth, verbose logging,
// and retry. Returns raw body + HTTP status; non-2xx is mapped to *errs.Error.
func (c *Client) do(ctx context.Context, method string, u *url.URL, body []byte) ([]byte, int, error) {
	if c.creds.Login == "" || c.creds.Password == "" {
		return nil, 0, errs.NewAuth(0,
			"no credentials configured — run 'dfseo init' or set DFSEO_LOGIN / DFSEO_PASSWORD")
	}

	endpoint := u.Path
	if endpoint == "" {
		endpoint = u.String()
	}
	// Strip the v3/ prefix from the logged endpoint so log entries match
	// the registry-facing path string.
	loggedEndpoint := strings.TrimPrefix(strings.TrimPrefix(endpoint, "/"), "v3/")

	var (
		respBytes []byte
		respCode  int
	)

	start := c.clock()
	defer func() {
		c.emitLogEntry(ctx, loggedEndpoint, respBytes, respCode, c.clock().Sub(start))
	}()

	err := c.withRetry(ctx, func(attempt int) (retry bool, err error) {
		req, rerr := c.buildRequest(ctx, method, u, body)
		if rerr != nil {
			return false, rerr
		}

		if c.verbose {
			c.logRequest(req, body)
		}

		resp, httpErr := c.httpClient.Do(req)
		if httpErr != nil {
			// Transport / DNS / timeout / connection-refused → retryable.
			if c.verbose {
				fmt.Fprintf(c.stderr, "! network error (attempt %d): %v\n\n", attempt+1, httpErr)
			}
			return true, errs.NewNetwork(fmt.Sprintf("reach %s: %v", u.String(), httpErr))
		}
		defer resp.Body.Close()

		raw, readErr := io.ReadAll(resp.Body)
		if readErr != nil {
			if c.verbose {
				fmt.Fprintf(c.stderr, "! read body error: %v\n\n", readErr)
			}
			return true, errs.NewNetwork(fmt.Sprintf("read %s: %v", u.String(), readErr))
		}

		if c.verbose {
			c.logResponse(resp, raw)
		}

		respBytes = raw
		respCode = resp.StatusCode

		switch {
		case resp.StatusCode >= 200 && resp.StatusCode < 300:
			return false, nil
		case resp.StatusCode >= 500:
			// Surface the structured error on every attempt; withRetry decides
			// whether to keep trying based on the retryable flag.
			return true, classifyHTTPError(resp.StatusCode, raw, endpoint)
		default:
			return false, classifyHTTPError(resp.StatusCode, raw, endpoint)
		}
	})

	return respBytes, respCode, err
}

// buildRequest composes the outgoing *http.Request with auth + UA + ctx.
func (c *Client) buildRequest(ctx context.Context, method string, u *url.URL, body []byte) (*http.Request, error) {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), reader)
	if err != nil {
		return nil, errs.NewNetwork(fmt.Sprintf("build request: %v", err))
	}
	req.SetBasicAuth(c.creds.Login, c.creds.Password)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", c.userAgent)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return req, nil
}

// classifyHTTPError maps an HTTP status + body to a typed *errs.Error.
//
// The body is parsed defensively: DataForSEO wraps non-2xx in a JSON envelope
// with a status_code field, but upstream proxies, load balancers, or outages
// may return plain HTML or an empty body. We fall back to httpStatus*100 so
// the hints registry still lands on a sensible family (401 → 40100 etc.).
func classifyHTTPError(httpStatus int, body []byte, endpoint string) *errs.Error {
	apiCode := extractStatusCode(body, httpStatus)
	switch httpStatus {
	case http.StatusUnauthorized, http.StatusForbidden:
		return errs.NewAuth(apiCode,
			fmt.Sprintf("credentials rejected by DataForSEO (HTTP %d)", httpStatus))
	default:
		return errs.NewAPI(apiCode,
			fmt.Sprintf("HTTP %d from DataForSEO", httpStatus), endpoint)
	}
}

// extractStatusCode pulls DataForSEO's 5-digit status_code from the envelope,
// else synthesizes one from the HTTP status so hint-family lookups still work.
func extractStatusCode(body []byte, httpStatus int) int {
	if len(body) == 0 {
		return httpStatus * 100
	}
	var env struct {
		StatusCode int `json:"status_code"`
	}
	if err := json.Unmarshal(body, &env); err == nil && env.StatusCode > 0 {
		return env.StatusCode
	}
	return httpStatus * 100
}

// ResolveEnv picks the active env given --sandbox / --live flags and the
// config default. Precedence: --sandbox > --live > cfg.DefaultEnv > "live".
// Both flags set simultaneously → *errs.NewUsage.
func ResolveEnv(cfg *config.Config, sandboxFlag, liveFlag bool) (Env, error) {
	if sandboxFlag && liveFlag {
		return "", errs.NewUsage("--sandbox and --live are mutually exclusive")
	}
	if sandboxFlag {
		return EnvSandbox, nil
	}
	if liveFlag {
		return EnvLive, nil
	}
	if cfg != nil {
		switch cfg.DefaultEnv {
		case config.EnvSandbox:
			return EnvSandbox, nil
		case config.EnvLive, "":
			return EnvLive, nil
		default:
			return "", errs.NewUsage(
				fmt.Sprintf("config default_env %q is invalid (want live|sandbox)", cfg.DefaultEnv))
		}
	}
	return EnvLive, nil
}
