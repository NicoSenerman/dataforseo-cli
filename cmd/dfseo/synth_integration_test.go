package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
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

// recorded captures the salient parts of the most-recent request the fake
// DataForSEO server observed. Concurrency note: the integration tests are
// sequential per subtest so a plain struct with atomic counter is enough.
type recorded struct {
	method     string
	path       string
	rawQuery   string
	authHeader string
	body       []byte
	hits       atomic.Int64
}

// newFakeDFSServer returns an httptest server that records each request and
// responds with the provided envelope. The handler is intentionally loose
// (single handler regardless of path) so individual subtests can assert on
// the recorded request exactly.
func newFakeDFSServer(t *testing.T, rec *recorded, envelope map[string]any) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.hits.Add(1)
		rec.method = r.Method
		rec.path = r.URL.Path
		rec.rawQuery = r.URL.RawQuery
		rec.authHeader = r.Header.Get("Authorization")
		if r.Body != nil {
			b, _ := io.ReadAll(r.Body)
			rec.body = b
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(envelope)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// installRegistryFor builds a 1-entry registry from the given Entry and
// installs it on a fresh cobra root, injecting deps that point all HTTP at
// srv. Returns the leaf command ready to RunE.
func installRegistryFor(t *testing.T, tmp string, srv *httptest.Server, entry registry.Entry) (*cobra.Command, *cache.Store) {
	t.Helper()

	store, err := cache.New(cache.Options{Root: filepath.Join(tmp, "dfseo")})
	if err != nil {
		t.Fatalf("cache.New: %v", err)
	}

	factory := func(_ httpclient.Env, creds httpclient.Credentials, _ string, _ logs.Writer) (*httpclient.Client, error) {
		return httpclient.New(httpclient.Options{BaseURL: srv.URL, Creds: creds})
	}

	reg := &registry.Registry{Entries: []registry.Entry{entry}}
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

	// Walk down the synthesized tree to the leaf.
	segs := append([]string{entry.Category}, entry.Subcommand...)
	leaf := findCobra(t, root, segs)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	leaf.SetContext(ctx)
	return leaf, store
}

// setEnvAndGlobals locks every test into a known auth + globals baseline. We
// rely on auth.Load reading env vars first so no keychain is touched.
func setEnvAndGlobals(t *testing.T) string {
	t.Helper()
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", tmp)
	t.Setenv(auth.EnvLogin, "testlogin")
	t.Setenv(auth.EnvPassword, "testpass")
	resetCLIGlobalsForTest()
	return tmp
}

// ---------------------------------------------------------------------------
// SERP — google organic live. Asserts on POST body shape (keyword,
// location_code, language_code, depth), Basic auth header, JSON output, the
// default envelope strip, --raw retention, --filter projection, --limit
// truncation, and cache miss-then-hit.
// ---------------------------------------------------------------------------

func TestSynthIntegration_SERP_GoogleOrganicLive(t *testing.T) {
	tmp := setEnvAndGlobals(t)

	// Envelope with 3 result-level entries under a single task. After strip
	// this becomes a list of 3 items (len(result) > 1), which is the shape
	// --limit actually truncates (FR-014: list-typed roots only, nested items
	// are never dropped).
	envelope := map[string]any{
		"status_code":    20000,
		"status_message": "Ok.",
		"tasks_count":    1,
		"tasks": []any{map[string]any{
			"id":          "01010101-0000-0000-0000-000000000000",
			"status_code": 20000,
			"result": []any{
				map[string]any{"keyword": "pizza", "rank_group": 1, "title": "t1", "url": "u1"},
				map[string]any{"keyword": "pizza", "rank_group": 2, "title": "t2", "url": "u2"},
				map[string]any{"keyword": "pizza", "rank_group": 3, "title": "t3", "url": "u3"},
			},
		}},
	}

	rec := &recorded{}
	srv := newFakeDFSServer(t, rec, envelope)

	entry := registry.Entry{
		Category:    "serp",
		Subcommand:  []string{"google", "organic", "live"},
		Path:        "serp/google/organic/live/regular",
		Method:      "POST",
		Mode:        "live",
		Description: "Google organic SERP live",
		Flags: []registry.Flag{
			{Name: "keyword", Type: "string", Required: true, Help: "kw"},
			{Name: "location-code", Type: "int", BodyKey: "location_code"},
			{Name: "language-code", Type: "string", BodyKey: "language_code"},
			{Name: "depth", Type: "int", Default: 10},
		},
		Defaults: map[string]any{"location_code": 2840, "language_code": "en"},
	}

	cli.Active.Format = "json"
	cli.Active.Limit = 2 // force list truncation

	leaf, _ := installRegistryFor(t, tmp, srv, entry)

	if err := leaf.Flags().Set("keyword", "pizza"); err != nil {
		t.Fatalf("set keyword: %v", err)
	}

	var out bytes.Buffer
	leaf.SetOut(&out)
	if err := leaf.RunE(leaf, nil); err != nil {
		t.Fatalf("run: %v", err)
	}

	// --- Request assertions.
	if got, want := rec.method, "POST"; got != want {
		t.Errorf("method: got %q want %q", got, want)
	}
	if got, want := rec.path, "/serp/google/organic/live/regular"; got != want {
		t.Errorf("path: got %q want %q", got, want)
	}
	if !strings.HasPrefix(rec.authHeader, "Basic ") {
		t.Errorf("auth header: want Basic prefix, got %q", rec.authHeader)
	}
	// The raw creds are NOT redacted on the wire — that's only for --verbose logs.
	if tok := strings.TrimPrefix(rec.authHeader, "Basic "); tok != "" {
		dec, err := base64.StdEncoding.DecodeString(tok)
		if err != nil {
			t.Errorf("Authorization base64 decode: %v", err)
		}
		if got := string(dec); got != "testlogin:testpass" {
			t.Errorf("Basic creds on wire: got %q", got)
		}
	}

	// POST body shape: DataForSEO requires a one-element array of task objects.
	var batch []map[string]any
	if err := json.Unmarshal(rec.body, &batch); err != nil {
		t.Fatalf("body not JSON array: %v\n%s", err, rec.body)
	}
	if len(batch) != 1 {
		t.Fatalf("want 1-element batch, got %d: %s", len(batch), rec.body)
	}
	body := batch[0]
	if body["keyword"] != "pizza" {
		t.Errorf("body.keyword = %v, want pizza", body["keyword"])
	}
	// location_code ultimately goes through float64 round-trip via json.
	if got, _ := body["location_code"].(float64); got != 2840 {
		t.Errorf("body.location_code = %v (%T), want 2840", body["location_code"], body["location_code"])
	}
	if body["language_code"] != "en" {
		t.Errorf("body.language_code = %v, want en", body["language_code"])
	}
	if got, _ := body["depth"].(float64); got != 10 {
		t.Errorf("body.depth = %v (%T), want 10", body["depth"], body["depth"])
	}

	// --- Output assertions: --format json emits JSON (not TOON), envelope
	// stripped by default, --limit truncates to 2 items.
	raw := out.Bytes()
	if !json.Valid(raw) {
		t.Fatalf("output not valid JSON:\n%s", raw)
	}
	if strings.Contains(string(raw), `"status_code"`) || strings.Contains(string(raw), `"tasks"`) {
		t.Errorf("envelope not stripped by default:\n%s", raw)
	}
	// Stripped shape is the concatenated result[] list (len > 1 keeps it as
	// a list), and --limit 2 truncates that root list to 2 elements.
	var decoded []map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("decoding stripped output: %v\n%s", err, raw)
	}
	if len(decoded) != 2 {
		t.Errorf("limit=2 truncation failed: got %d items", len(decoded))
	}
	if decoded[0]["title"] != "t1" {
		t.Errorf("first row not t1: %v", decoded[0])
	}

	// Cache behavior: first call was a miss. Second identical call must not
	// hit the server at all.
	firstHits := rec.hits.Load()
	if firstHits != 1 {
		t.Fatalf("expected 1 HTTP hit after first call, got %d", firstHits)
	}
	out.Reset()
	if err := leaf.RunE(leaf, nil); err != nil {
		t.Fatalf("second run: %v", err)
	}
	if got := rec.hits.Load(); got != firstHits {
		t.Errorf("cache miss on second call: hits went %d -> %d", firstHits, got)
	}
}

// TestSynthIntegration_SERP_RawKeepsEnvelope exercises --raw semantics against
// the same endpoint. Runs in a fresh subtest so its own XDG/cache state does
// not interfere with the cache-hit subtest above.
func TestSynthIntegration_SERP_RawKeepsEnvelope(t *testing.T) {
	tmp := setEnvAndGlobals(t)

	envelope := map[string]any{
		"status_code":    20000,
		"status_message": "Ok.",
		"tasks": []any{map[string]any{
			"result": []any{map[string]any{"items": []any{
				map[string]any{"title": "a", "url": "u1"},
			}}},
		}},
	}
	rec := &recorded{}
	srv := newFakeDFSServer(t, rec, envelope)

	entry := registry.Entry{
		Category: "serp", Subcommand: []string{"google", "organic", "live"},
		Path: "serp/google/organic/live/regular", Method: "POST", Mode: "live",
		Description: "Google organic SERP live",
		Flags:       []registry.Flag{{Name: "keyword", Type: "string", Required: true}},
	}

	cli.Active.Format = "json"
	cli.Active.Raw = true

	leaf, _ := installRegistryFor(t, tmp, srv, entry)
	_ = leaf.Flags().Set("keyword", "pizza")

	var out bytes.Buffer
	leaf.SetOut(&out)
	if err := leaf.RunE(leaf, nil); err != nil {
		t.Fatalf("run: %v", err)
	}
	s := out.String()
	if !strings.Contains(s, `"status_code"`) || !strings.Contains(s, `"tasks"`) {
		t.Fatalf("--raw should keep envelope keys, got:\n%s", s)
	}
}

// TestSynthIntegration_SERP_FilterProjects runs --filter items[*].{title,url}
// to confirm JSONPath + object projection survives end-to-end.
func TestSynthIntegration_SERP_FilterProjects(t *testing.T) {
	tmp := setEnvAndGlobals(t)

	envelope := map[string]any{
		"status_code": 20000,
		"tasks": []any{map[string]any{"result": []any{map[string]any{
			"items": []any{
				map[string]any{"title": "a", "url": "u1", "extra": "x"},
				map[string]any{"title": "b", "url": "u2", "extra": "y"},
			},
		}}}},
	}
	rec := &recorded{}
	srv := newFakeDFSServer(t, rec, envelope)

	entry := registry.Entry{
		Category: "serp", Subcommand: []string{"google", "organic", "live"},
		Path: "serp/google/organic/live/regular", Method: "POST", Mode: "live",
		Description: "Google organic SERP live",
		Flags:       []registry.Flag{{Name: "keyword", Type: "string", Required: true}},
	}
	cli.Active.Format = "json"
	cli.Active.Filter = "items[*].{title,url}"
	cli.Active.Limit = 0

	leaf, _ := installRegistryFor(t, tmp, srv, entry)
	_ = leaf.Flags().Set("keyword", "pizza")

	var out bytes.Buffer
	leaf.SetOut(&out)
	if err := leaf.RunE(leaf, nil); err != nil {
		t.Fatalf("run: %v", err)
	}
	// Expect a list of 2 objects with exactly title+url.
	var rows []map[string]any
	if err := json.Unmarshal(out.Bytes(), &rows); err != nil {
		t.Fatalf("not JSON list: %v\n%s", err, out.String())
	}
	if len(rows) != 2 {
		t.Fatalf("want 2 rows, got %d: %s", len(rows), out.String())
	}
	for _, r := range rows {
		if _, ok := r["extra"]; ok {
			t.Errorf("projection leaked extra key: %v", r)
		}
		if r["title"] == nil || r["url"] == nil {
			t.Errorf("projection missing title/url: %v", r)
		}
	}
}

// TestSynthIntegration_SERP_SummaryShape exercises --summary end-to-end (FR-015).
// Asserts the output keeps envelope aggregates, scalar fields on result[0],
// and collapses items[] to {count, items} truncated by --limit.
func TestSynthIntegration_SERP_SummaryShape(t *testing.T) {
	tmp := setEnvAndGlobals(t)

	envelope := map[string]any{
		"status_code":    20000,
		"status_message": "Ok.",
		"cost":           0.002,
		"tasks_count":    1,
		"tasks_error":    0,
		"tasks": []any{map[string]any{
			"result": []any{map[string]any{
				"keyword":          "pizza",
				"se_results_count": 2450000000,
				"items_count":      5,
				"items": []any{
					map[string]any{"title": "t1", "url": "u1"},
					map[string]any{"title": "t2", "url": "u2"},
					map[string]any{"title": "t3", "url": "u3"},
					map[string]any{"title": "t4", "url": "u4"},
					map[string]any{"title": "t5", "url": "u5"},
				},
			}},
		}},
	}
	rec := &recorded{}
	srv := newFakeDFSServer(t, rec, envelope)

	entry := registry.Entry{
		Category: "serp", Subcommand: []string{"google", "organic", "live"},
		Path: "serp/google/organic/live/regular", Method: "POST", Mode: "live",
		Description: "Google organic SERP live",
		Flags:       []registry.Flag{{Name: "keyword", Type: "string", Required: true}},
	}

	cli.Active.Format = "json"
	cli.Active.Summary = true
	cli.Active.Limit = 2

	leaf, _ := installRegistryFor(t, tmp, srv, entry)
	_ = leaf.Flags().Set("keyword", "pizza")

	var out bytes.Buffer
	leaf.SetOut(&out)
	if err := leaf.RunE(leaf, nil); err != nil {
		t.Fatalf("run: %v", err)
	}

	var got map[string]any
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("not JSON object: %v\n%s", err, out.String())
	}
	for _, k := range []string{"status_code", "cost", "tasks_count"} {
		if _, ok := got[k]; !ok {
			t.Errorf("--summary lost envelope aggregate %q: %v", k, got)
		}
	}
	if got["keyword"] != "pizza" {
		t.Errorf("expected scalar keyword retained, got %v", got["keyword"])
	}
	itemsBlock, ok := got["items"].(map[string]any)
	if !ok {
		t.Fatalf("expected items collapsed to {count,items}, got %T: %v", got["items"], got["items"])
	}
	if c, _ := itemsBlock["count"].(float64); c != 5 {
		t.Errorf("expected items.count=5 (full size), got %v", itemsBlock["count"])
	}
	itemsArr, _ := itemsBlock["items"].([]any)
	if len(itemsArr) != 2 {
		t.Errorf("expected --limit=2 truncation, got %d items", len(itemsArr))
	}
}

// ---------------------------------------------------------------------------
// Labs — keyword-overview. Confirms stringSlice body shape, envelope strip,
// and JSON output.
// ---------------------------------------------------------------------------

func TestSynthIntegration_Labs_KeywordOverviewLive(t *testing.T) {
	tmp := setEnvAndGlobals(t)

	envelope := map[string]any{
		"status_code": 20000,
		"tasks": []any{map[string]any{
			"result": []any{map[string]any{
				"total_count": 2,
				"items": []any{
					map[string]any{"keyword": "running shoes", "search_volume": 301000, "cpc": 1.34},
					map[string]any{"keyword": "trail runners", "search_volume": 40500, "cpc": 0.88},
				},
			}},
		}},
	}
	rec := &recorded{}
	srv := newFakeDFSServer(t, rec, envelope)

	entry := registry.Entry{
		Category:    "labs",
		Subcommand:  []string{"google", "keyword-overview", "live"},
		Path:        "dataforseo_labs/google/keyword_overview/live",
		Method:      "POST",
		Mode:        "live",
		Description: "Labs keyword overview",
		Flags: []registry.Flag{
			{Name: "keywords", Type: "stringSlice", Required: true},
			{Name: "location-code", Type: "int", BodyKey: "location_code"},
			{Name: "language-code", Type: "string", BodyKey: "language_code"},
		},
		Defaults: map[string]any{"location_code": 2840, "language_code": "en"},
	}
	cli.Active.Format = "json"

	leaf, _ := installRegistryFor(t, tmp, srv, entry)
	_ = leaf.Flags().Set("keywords", "running shoes")
	_ = leaf.Flags().Set("keywords", "trail runners")

	var out bytes.Buffer
	leaf.SetOut(&out)
	if err := leaf.RunE(leaf, nil); err != nil {
		t.Fatalf("run: %v", err)
	}

	if rec.path != "/dataforseo_labs/google/keyword_overview/live" {
		t.Errorf("unexpected path %q", rec.path)
	}

	var batch []map[string]any
	if err := json.Unmarshal(rec.body, &batch); err != nil {
		t.Fatalf("body not JSON array: %v\n%s", err, rec.body)
	}
	if len(batch) != 1 {
		t.Fatalf("want 1-element batch, got %d: %s", len(batch), rec.body)
	}
	body := batch[0]
	kws, ok := body["keywords"].([]any)
	if !ok {
		t.Fatalf("body.keywords wrong type: %#v", body["keywords"])
	}
	if len(kws) != 2 || kws[0] != "running shoes" || kws[1] != "trail runners" {
		t.Errorf("keywords slice mismatch: %v", kws)
	}
	if body["language_code"] != "en" {
		t.Errorf("language_code missing on wire: %v", body)
	}

	// Output stripped and valid JSON.
	if !json.Valid(out.Bytes()) {
		t.Fatalf("not valid JSON output:\n%s", out.String())
	}
	if strings.Contains(out.String(), `"tasks"`) {
		t.Errorf("envelope not stripped by default:\n%s", out.String())
	}
}

// ---------------------------------------------------------------------------
// Backlinks — summary. Exercises bool + string defaults on the POST body.
// ---------------------------------------------------------------------------

func TestSynthIntegration_Backlinks_SummaryLive(t *testing.T) {
	tmp := setEnvAndGlobals(t)

	envelope := map[string]any{
		"status_code": 20000,
		"tasks": []any{map[string]any{
			"result": []any{map[string]any{
				"target":                   "example.com",
				"rank":                     612,
				"backlinks":                184392,
				"referring_domains":        4821,
				"backlinks_spam_score":     12,
				"referring_domains_nofollow": 612,
			}},
		}},
	}
	rec := &recorded{}
	srv := newFakeDFSServer(t, rec, envelope)

	entry := registry.Entry{
		Category:    "backlinks",
		Subcommand:  []string{"summary", "live"},
		Path:        "backlinks/summary/live",
		Method:      "POST",
		Mode:        "live",
		Description: "Backlinks summary live",
		Flags: []registry.Flag{
			{Name: "target", Type: "string", Required: true},
			{Name: "include-subdomains", Type: "bool", Default: true, BodyKey: "include_subdomains"},
			{Name: "rank-scale", Type: "string", Default: "one_hundred", BodyKey: "rank_scale"},
		},
		Defaults: map[string]any{
			"include_subdomains": true,
			"rank_scale":         "one_hundred",
		},
	}
	cli.Active.Format = "json"

	leaf, _ := installRegistryFor(t, tmp, srv, entry)
	_ = leaf.Flags().Set("target", "example.com")

	var out bytes.Buffer
	leaf.SetOut(&out)
	if err := leaf.RunE(leaf, nil); err != nil {
		t.Fatalf("run: %v", err)
	}

	if rec.path != "/backlinks/summary/live" {
		t.Errorf("path: got %q", rec.path)
	}

	var batch []map[string]any
	if err := json.Unmarshal(rec.body, &batch); err != nil {
		t.Fatalf("body not JSON array: %v\n%s", err, rec.body)
	}
	if len(batch) != 1 {
		t.Fatalf("want 1-element batch, got %d: %s", len(batch), rec.body)
	}
	body := batch[0]
	if body["target"] != "example.com" {
		t.Errorf("target wrong: %v", body["target"])
	}
	if body["include_subdomains"] != true {
		t.Errorf("include_subdomains should be bool true, got %v (%T)", body["include_subdomains"], body["include_subdomains"])
	}
	if body["rank_scale"] != "one_hundred" {
		t.Errorf("rank_scale wrong: %v", body["rank_scale"])
	}

	// Stripped output: single-task single-result unwraps to the summary object.
	var decoded map[string]any
	if err := json.Unmarshal(out.Bytes(), &decoded); err != nil {
		t.Fatalf("output not JSON: %v\n%s", err, out.String())
	}
	if decoded["target"] != "example.com" {
		t.Errorf("stripped output missing target: %v", decoded)
	}
}

// ---------------------------------------------------------------------------
// Sandbox routing — confirms --sandbox flips the env that reaches the
// ClientFactory so its choice of base URL comes through. We wire two
// httptest servers (live + sandbox) and assert the sandbox one is hit.
// ---------------------------------------------------------------------------

func TestSynthIntegration_SandboxRouting(t *testing.T) {
	tmp := setEnvAndGlobals(t)

	envelope := map[string]any{
		"status_code": 20000,
		"tasks": []any{map[string]any{
			"result": []any{map[string]any{"items": []any{
				map[string]any{"title": "sbx"},
			}}},
		}},
	}

	recLive := &recorded{}
	liveSrv := newFakeDFSServer(t, recLive, envelope)
	recSbx := &recorded{}
	sbxSrv := newFakeDFSServer(t, recSbx, envelope)

	factory := func(env httpclient.Env, creds httpclient.Credentials, _ string, _ logs.Writer) (*httpclient.Client, error) {
		base := liveSrv.URL
		if env == httpclient.EnvSandbox {
			base = sbxSrv.URL
		}
		return httpclient.New(httpclient.Options{BaseURL: base, Creds: creds})
	}

	store, err := cache.New(cache.Options{Root: filepath.Join(tmp, "dfseo")})
	if err != nil {
		t.Fatalf("cache.New: %v", err)
	}
	entry := registry.Entry{
		Category: "serp", Subcommand: []string{"google", "organic", "live"},
		Path: "serp/google/organic/live/regular", Method: "POST", Mode: "live",
		Description: "Google organic SERP live",
		Flags:       []registry.Flag{{Name: "keyword", Type: "string", Required: true}},
	}
	reg := &registry.Registry{Entries: []registry.Entry{entry}}
	root := &cobra.Command{Use: "dfseo"}
	if err := registry.Install(root, reg, registry.Deps{
		Cfg: config.Default(), Store: store, Globals: cli.Active, NewClient: factory,
	}); err != nil {
		t.Fatalf("Install: %v", err)
	}

	// Sandbox branch: cli.Active.Sandbox routes the factory to sbxSrv.
	cli.Active.Sandbox = true
	cli.Active.Live = false
	cli.Active.Format = "json"

	leaf := findCobra(t, root, []string{"serp", "google", "organic", "live"})
	leaf.SetContext(context.Background())
	_ = leaf.Flags().Set("keyword", "pizza")
	var out bytes.Buffer
	leaf.SetOut(&out)
	if err := leaf.RunE(leaf, nil); err != nil {
		t.Fatalf("sandbox run: %v", err)
	}

	if recSbx.hits.Load() != 1 {
		t.Errorf("sandbox hits = %d, want 1", recSbx.hits.Load())
	}
	if recLive.hits.Load() != 0 {
		t.Errorf("live leaked a request (hits=%d) under --sandbox", recLive.hits.Load())
	}
}

// ---------------------------------------------------------------------------
// FR-016 — curated default_fields projection. Drives a synthesized SERP
// command against a multi-result envelope (so the post-strip root is a list
// of objects, where applyDefaultFields actually fires) and asserts:
//   - keys not in default_fields (e.g. "extra", "description") are dropped;
//   - keys in default_fields ("rank_group", "title", "url") survive;
//   - the projected JSON is strictly shorter than the unprojected JSON.
//
// The endpoint here mirrors registry/serp.yaml's curated entry for
// google/organic/live (default_fields: rank_group, rank_absolute, type, title,
// url, description). This is the single integration check the v0.5
// default-fields curation pass is supposed to add per spec.
// ---------------------------------------------------------------------------

func TestSynthIntegration_DefaultFields_ProjectsAndShrinks(t *testing.T) {
	tmp := setEnvAndGlobals(t)

	// Multi-result envelope so the stripped root is []any (list of objects).
	// Each item carries a verbose `description` plus an `extra` key that the
	// curation deliberately omits.
	envelope := map[string]any{
		"status_code": 20000,
		"tasks": []any{map[string]any{
			"id": "deadbeef-0000-0000-0000-000000000000",
			"result": []any{
				map[string]any{
					"type":          "organic",
					"rank_group":    1,
					"rank_absolute": 1,
					"title":         "T1",
					"url":           "https://example.test/a",
					"description":   strings.Repeat("verbose description payload ", 20),
					"extra":         strings.Repeat("noise ", 50),
				},
				map[string]any{
					"type":          "organic",
					"rank_group":    2,
					"rank_absolute": 2,
					"title":         "T2",
					"url":           "https://example.test/b",
					"description":   strings.Repeat("more verbose description ", 20),
					"extra":         strings.Repeat("noise ", 50),
				},
			},
		}},
	}
	rec := &recorded{}
	srv := newFakeDFSServer(t, rec, envelope)

	// Curate exactly the v0.1 SERP google-organic projection — title + url +
	// rank_* but NOT description / extra. This is what registry/serp.yaml
	// currently sets, mirrored here so the test does not depend on the
	// embedded YAML loader.
	entry := registry.Entry{
		Category:    "serp",
		Subcommand:  []string{"google", "organic", "live"},
		Path:        "serp/google/organic/live/regular",
		Method:      "POST",
		Mode:        "live",
		Description: "Google organic SERP live",
		Flags:       []registry.Flag{{Name: "keyword", Type: "string", Required: true}},
		DefaultFields: []string{
			"rank_group",
			"rank_absolute",
			"type",
			"title",
			"url",
		},
	}

	cli.Active.Format = "json"
	cli.Active.Limit = 0

	leaf, _ := installRegistryFor(t, tmp, srv, entry)
	_ = leaf.Flags().Set("keyword", "pizza")

	var projected bytes.Buffer
	leaf.SetOut(&projected)
	if err := leaf.RunE(leaf, nil); err != nil {
		t.Fatalf("projected run: %v", err)
	}

	var rows []map[string]any
	if err := json.Unmarshal(projected.Bytes(), &rows); err != nil {
		t.Fatalf("projected output not JSON list: %v\n%s", err, projected.String())
	}
	if len(rows) != 2 {
		t.Fatalf("expected 2 rows, got %d: %s", len(rows), projected.String())
	}
	for _, r := range rows {
		if _, leaked := r["description"]; leaked {
			t.Errorf("default_fields leaked 'description': %v", r)
		}
		if _, leaked := r["extra"]; leaked {
			t.Errorf("default_fields leaked 'extra': %v", r)
		}
		if r["title"] == nil || r["url"] == nil {
			t.Errorf("default_fields dropped expected keys: %v", r)
		}
	}

	// Now compare against the same call with default_fields disabled — using
	// --raw forces the pipeline to skip both envelope-strip AND
	// default-fields, so we get the entire envelope + every key on every row.
	// Re-install on a fresh tempdir so the second run is independent and the
	// disk cache from the first run can't shadow it.
	tmp2 := setEnvAndGlobals(t)
	rec2 := &recorded{}
	srv2 := newFakeDFSServer(t, rec2, envelope)
	leaf2, _ := installRegistryFor(t, tmp2, srv2, entry)
	_ = leaf2.Flags().Set("keyword", "pizza")
	cli.Active.Format = "json"
	cli.Active.Limit = 0
	cli.Active.Raw = true
	defer func() { cli.Active.Raw = false }()

	var unprojected bytes.Buffer
	leaf2.SetOut(&unprojected)
	if err := leaf2.RunE(leaf2, nil); err != nil {
		t.Fatalf("unprojected run: %v", err)
	}
	// --raw keeps the entire envelope; the verbose `description` and `extra`
	// keys must still be present somewhere in the JSON.
	if !strings.Contains(unprojected.String(), `"description"`) {
		t.Errorf("--raw output missing 'description' key (mock envelope shape changed?): %s", unprojected.String())
	}
	if !strings.Contains(unprojected.String(), `"extra"`) {
		t.Errorf("--raw output missing 'extra' key: %s", unprojected.String())
	}

	// The whole point of FR-016: projected is *shorter* than the same call
	// rendered without curation. We compare byte lengths because that's what
	// K2's token-savings target reduces to in practice.
	if projected.Len() >= unprojected.Len() {
		t.Errorf("default_fields failed to shrink output: projected=%d, unprojected=%d",
			projected.Len(), unprojected.Len())
	}
}
