package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"github.com/KLIXPERT-io/dataforseo-cli/internal/auth"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/cli"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/config"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/httpclient"
	"github.com/KLIXPERT-io/dataforseo-cli/internal/version"
	"github.com/spf13/cobra"
)

// `dfseo auth status` (FR-009) prints the active credential source, redacted
// login, remaining account balance, and pinned OpenAPI commit. Implementation
// notes:
//
//   - The balance comes from /v3/appendix/user_data, which `dfseo init`
//     already pings at verify time — same call, same shape.
//   - We deliberately avoid the on-disk cache (it's a status check, not an
//     API query). Repeated invocations within the same process get a 30s
//     in-memory layer so doc-driven tooling that fans out to status doesn't
//     spam DataForSEO.
//   - When credentials are absent (SourceNone) we still render every line
//     so an LLM caller can parse the same shape regardless of state.

const authStatusCacheTTL = 30 * time.Second

// authStatusCmd is wired as a child of initCmd ("dfseo init"/"dfseo auth"
// already share aliases). We expose it as `dfseo auth status` because that's
// what FR-009 specifies; users who type `dfseo init status` get the same.
var authStatusCmd = &cobra.Command{
	Use:   "status",
	Short: "Print credential source, login, balance, and pinned spec SHA (FR-009)",
	Long: `Reports four lines:

  source: keychain | env | none
  login:  <redacted email if known>
  balance: $<X> remaining
  spec_commit: <openapi sha>

balance is fetched from /v3/appendix/user_data and cached in-memory for ~30s
within a single process. The on-disk response cache is deliberately bypassed —
status is a health check, not an API query.`,
	RunE: runAuthStatus,
}

func init() {
	initCmd.AddCommand(authStatusCmd)
}

// userDataResponse models the subset of /v3/appendix/user_data we read.
// DataForSEO returns money.balance as a USD float and tasks.cost details we
// ignore. Fields are intentionally permissive so a future shape change
// degrades to "balance unknown" rather than a hard failure.
type userDataResponse struct {
	StatusCode int `json:"status_code"`
	Tasks      []struct {
		StatusCode int   `json:"status_code"`
		Result     []any `json:"result"`
	} `json:"tasks"`
}

// authStatusFetcher is the test seam: tests inject a func that returns a
// raw JSON body without spinning up an httptest server. Production leaves
// this nil and falls through to the live transport.
var authStatusFetcher func(ctx context.Context, env httpclient.Env, creds httpclient.Credentials) ([]byte, error)

// in-memory cache (process-lifetime). The map is keyed by env so a user
// flipping --sandbox doesn't read a live balance. Mutex guards the read
// because tests run subtests in parallel.
var (
	authStatusMu    sync.Mutex
	authStatusCache = map[httpclient.Env]authStatusEntry{}
)

type authStatusEntry struct {
	body     []byte
	cachedAt time.Time
}

// authStatusClock lets tests pin time so the 30s cache TTL is deterministic.
var authStatusClock = time.Now

func runAuthStatus(cmd *cobra.Command, _ []string) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}

	creds, src, loadErr := auth.Load(cfg)
	// loadErr means env-half or keychain failure — still print what we know.
	// Source is "none" in that branch.

	env, envErr := httpclient.ResolveEnv(cfg, cli.Active.Sandbox, cli.Active.Live)
	if envErr != nil {
		return envErr
	}

	balance := "unknown"
	switch {
	case src == auth.SourceNone || loadErr != nil:
		// no creds → no balance fetch
	default:
		body, ferr := fetchUserData(cmd.Context(), env, creds)
		if ferr == nil {
			balance = formatBalance(body)
		} else {
			// Keep the line shape but surface the error in the value so a
			// caller sees why we couldn't query (e.g. rate-limited / network).
			balance = "error: " + ferr.Error()
		}
	}

	return writeAuthStatus(cmd.OutOrStdout(), authStatusView{
		Source:     src,
		Login:      creds.Login,
		Balance:    balance,
		SpecCommit: version.OpenAPISpecSHA,
	})
}

// authStatusView is the data shape rendered by writeAuthStatus. Kept as its
// own type so the test can build views directly without a registered http
// fetcher (the rendering logic is the bug-prone bit, not the call).
type authStatusView struct {
	Source     auth.Source
	Login      string
	Balance    string
	SpecCommit string
}

// writeAuthStatus renders v as the FR-009 four-line block. We use tabwriter
// to keep the colons aligned, which matches the "key: value" feel of the
// existing version command.
func writeAuthStatus(w io.Writer, v authStatusView) error {
	tw := tabwriter.NewWriter(w, 0, 0, 1, ' ', 0)
	fmt.Fprintf(tw, "source:\t%s\n", v.Source)
	fmt.Fprintf(tw, "login:\t%s\n", redactLogin(v.Login))
	fmt.Fprintf(tw, "balance:\t%s\n", v.Balance)
	commit := strings.TrimSpace(v.SpecCommit)
	if commit == "" {
		commit = "unset"
	}
	fmt.Fprintf(tw, "spec_commit:\t%s\n", commit)
	return tw.Flush()
}

// redactLogin shows enough of the email to confirm "yes that's me" without
// pasting it into a terminal screenshot. Rules: empty → "(none)"; no '@' →
// first 2 chars + "***"; with '@' → first 2 chars of local + "***@" + domain.
func redactLogin(login string) string {
	login = strings.TrimSpace(login)
	if login == "" {
		return "(none)"
	}
	at := strings.IndexByte(login, '@')
	if at <= 0 {
		// no domain to anchor on — preserve a small prefix only
		if len(login) <= 2 {
			return login + "***"
		}
		return login[:2] + "***"
	}
	local := login[:at]
	domain := login[at:]
	if len(local) <= 2 {
		return local + "***" + domain
	}
	return local[:2] + "***" + domain
}

// formatBalance pulls money.balance from /v3/appendix/user_data and returns
// it as a "$<n.nn> remaining" string. Defensive parsing: malformed bodies or
// missing fields return "unknown" so the line shape stays stable.
func formatBalance(body []byte) string {
	var env userDataResponse
	if err := json.Unmarshal(body, &env); err != nil {
		return "unknown"
	}
	if len(env.Tasks) == 0 || len(env.Tasks[0].Result) == 0 {
		return "unknown"
	}
	first, ok := env.Tasks[0].Result[0].(map[string]any)
	if !ok {
		return "unknown"
	}
	moneyAny, ok := first["money"]
	if !ok {
		return "unknown"
	}
	money, ok := moneyAny.(map[string]any)
	if !ok {
		return "unknown"
	}
	bal, ok := money["balance"]
	if !ok {
		return "unknown"
	}
	switch n := bal.(type) {
	case float64:
		return fmt.Sprintf("$%.2f remaining", n)
	case int:
		return fmt.Sprintf("$%.2f remaining", float64(n))
	case json.Number:
		f, err := n.Float64()
		if err != nil {
			return "unknown"
		}
		return fmt.Sprintf("$%.2f remaining", f)
	default:
		return "unknown"
	}
}

// fetchUserData hits /v3/appendix/user_data with a 30s in-memory cache. Tests
// override authStatusFetcher to skip the real transport entirely.
func fetchUserData(ctx context.Context, env httpclient.Env, creds httpclient.Credentials) ([]byte, error) {
	authStatusMu.Lock()
	if e, ok := authStatusCache[env]; ok && authStatusClock().Sub(e.cachedAt) < authStatusCacheTTL {
		body := e.body
		authStatusMu.Unlock()
		return body, nil
	}
	authStatusMu.Unlock()

	if ctx == nil {
		c, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		ctx = c
	}

	var body []byte
	var err error
	if authStatusFetcher != nil {
		body, err = authStatusFetcher(ctx, env, creds)
	} else {
		body, err = liveFetchUserData(ctx, env, creds)
	}
	if err != nil {
		return nil, err
	}

	authStatusMu.Lock()
	authStatusCache[env] = authStatusEntry{body: body, cachedAt: authStatusClock()}
	authStatusMu.Unlock()
	return body, nil
}

// liveFetchUserData is the production fetcher: shared httpclient + Verify-style
// retry. We deliberately do not write to the on-disk cache — see the file
// header for rationale.
func liveFetchUserData(ctx context.Context, env httpclient.Env, creds httpclient.Credentials) ([]byte, error) {
	client, err := httpclient.New(httpclient.Options{
		Env:        env,
		Creds:      creds,
		Verbose:    cli.Active.Verbose,
		MaxRetries: 1, // user-facing status; fail fast like Verify
	})
	if err != nil {
		return nil, err
	}
	body, _, err := client.Get(ctx, "appendix/user_data", nil)
	return body, err
}

// resetAuthStatusCacheForTest clears the in-memory cache. Test helper —
// not exported through the package boundary because main is package main.
func resetAuthStatusCacheForTest() {
	authStatusMu.Lock()
	authStatusCache = map[httpclient.Env]authStatusEntry{}
	authStatusMu.Unlock()
}
